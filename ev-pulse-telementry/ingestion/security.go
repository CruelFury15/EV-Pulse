package main

import (
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

type runtimeMode string

const (
	developmentMode runtimeMode = "development"
	productionMode  runtimeMode = "production"

	proxyAuthHeader = "X-EVPulse-Proxy-Auth"
	proxyUserHeader = "X-Authenticated-User"
)

type MQTTClientConfig struct {
	Broker   string
	Username string
	Password string
	TLS      *tls.Config
}

type serviceAuthConfig struct {
	required   bool
	apiToken   string
	proxyToken string
}

func runtimeModeFromEnv() (runtimeMode, error) {
	value := strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV")))
	if value == "" {
		return developmentMode, nil
	}

	switch runtimeMode(value) {
	case developmentMode, productionMode:
		return runtimeMode(value), nil
	default:
		return "", fmt.Errorf("APP_ENV must be development or production")
	}
}

func requiredInfluxToken(mode runtimeMode) (string, error) {
	token := os.Getenv("INFLUXDB3_TOKEN")
	if strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("INFLUXDB3_TOKEN is required")
	}
	if err := validateSecretCharacters("INFLUXDB3_TOKEN", token); err != nil {
		return "", err
	}
	if mode == productionMode {
		if err := validateSecret("INFLUXDB3_TOKEN", token, 32); err != nil {
			return "", err
		}
	}

	return token, nil
}

func validateSecret(name, value string, minimumLength int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", name)
	}
	if err := validateSecretCharacters(name, value); err != nil {
		return err
	}
	if minimumLength > 0 && len(value) < minimumLength {
		return fmt.Errorf("%s must contain at least %d characters", name, minimumLength)
	}

	lowerValue := strings.ToLower(value)
	for _, placeholder := range []string{
		"your_",
		"change_me",
		"replace_me",
		"placeholder",
		"<",
		">",
	} {
		if strings.Contains(lowerValue, placeholder) {
			return fmt.Errorf("%s must not be a placeholder", name)
		}
	}

	return nil
}

func validateSecretCharacters(name, value string) error {
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return fmt.Errorf("%s must contain printable ASCII characters only", name)
		}
	}
	return nil
}

func serviceAuthConfigFromEnv(mode runtimeMode) (serviceAuthConfig, error) {
	config := serviceAuthConfig{
		apiToken:   os.Getenv("INGESTION_API_TOKEN"),
		proxyToken: os.Getenv("INGESTION_PROXY_AUTH_TOKEN"),
	}
	config.required = mode == productionMode ||
		config.apiToken != "" ||
		config.proxyToken != ""

	if mode == productionMode {
		if err := validateSecret("INGESTION_API_TOKEN", config.apiToken, 32); err != nil {
			return serviceAuthConfig{}, err
		}
		if err := validateSecret("INGESTION_PROXY_AUTH_TOKEN", config.proxyToken, 32); err != nil {
			return serviceAuthConfig{}, err
		}
		if subtle.ConstantTimeCompare(
			[]byte(config.apiToken),
			[]byte(config.proxyToken),
		) == 1 {
			return serviceAuthConfig{}, fmt.Errorf(
				"INGESTION_API_TOKEN and INGESTION_PROXY_AUTH_TOKEN must be different",
			)
		}
	}

	if config.apiToken != "" {
		if err := validateSecretCharacters("INGESTION_API_TOKEN", config.apiToken); err != nil {
			return serviceAuthConfig{}, err
		}
	}
	if config.proxyToken != "" {
		if err := validateSecretCharacters("INGESTION_PROXY_AUTH_TOKEN", config.proxyToken); err != nil {
			return serviceAuthConfig{}, err
		}
	}

	return config, nil
}

func (c serviceAuthConfig) authorized(r *http.Request) bool {
	if !c.required {
		return true
	}

	if c.apiToken != "" {
		const bearerPrefix = "Bearer "
		authorization := r.Header.Get("Authorization")
		if strings.HasPrefix(authorization, bearerPrefix) &&
			secureEqual(strings.TrimPrefix(authorization, bearerPrefix), c.apiToken) {
			return true
		}
	}

	return c.proxyToken != "" &&
		strings.TrimSpace(r.Header.Get(proxyUserHeader)) != "" &&
		secureEqual(r.Header.Get(proxyAuthHeader), c.proxyToken)
}

func secureEqual(left, right string) bool {
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}

func (c serviceAuthConfig) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.authorized(r) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func parseConfiguredOrigins(value string, mode runtimeMode) (map[string]struct{}, error) {
	if strings.TrimSpace(value) == "" {
		if mode == productionMode {
			return nil, fmt.Errorf("INGESTION_ALLOWED_ORIGINS is required in production")
		}
		value = "http://localhost:5173,http://127.0.0.1:5173"
	}

	origins := make(map[string]struct{})
	for _, candidate := range strings.Split(value, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}

		origin, err := normalizeOrigin(candidate)
		if err != nil {
			return nil, err
		}
		origins[origin] = struct{}{}
	}
	if len(origins) == 0 {
		return nil, fmt.Errorf("INGESTION_ALLOWED_ORIGINS must contain an origin")
	}

	return origins, nil
}

func normalizeOrigin(value string) (string, error) {
	if value == "*" {
		return "", fmt.Errorf("wildcard CORS origins are not allowed")
	}

	parsed, err := url.Parse(value)
	if err != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" ||
		parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", fmt.Errorf("INGESTION_ALLOWED_ORIGINS must contain valid HTTP origins")
	}

	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host), nil
}

func mqttClientConfigFromEnv(mode runtimeMode) (MQTTClientConfig, error) {
	broker := strings.TrimSpace(os.Getenv("MQTT_BROKER"))
	if broker == "" {
		if mode == productionMode {
			return MQTTClientConfig{}, fmt.Errorf("MQTT_BROKER is required in production")
		}
		broker = "tcp://localhost:1883"
	}

	parsed, err := url.Parse(broker)
	if err != nil ||
		(parsed.Scheme != "tcp" && parsed.Scheme != "ssl") ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return MQTTClientConfig{}, fmt.Errorf("MQTT_BROKER must be a tcp:// or ssl:// broker URL without credentials")
	}
	if err := validateURLPort(parsed); err != nil {
		return MQTTClientConfig{}, fmt.Errorf("MQTT_BROKER has an invalid port")
	}

	tlsEnabled := parsed.Scheme == "ssl"
	if rawTLS := strings.TrimSpace(os.Getenv("MQTT_TLS")); rawTLS != "" {
		configuredTLS := strings.EqualFold(rawTLS, "true")
		if !configuredTLS && !strings.EqualFold(rawTLS, "false") {
			return MQTTClientConfig{}, fmt.Errorf("MQTT_TLS must be true or false")
		}
		if configuredTLS != tlsEnabled {
			return MQTTClientConfig{}, fmt.Errorf("MQTT_TLS must match the MQTT_BROKER scheme")
		}
	}

	username := os.Getenv("MQTT_USERNAME")
	password := os.Getenv("MQTT_PASSWORD")
	if (username == "") != (password == "") {
		return MQTTClientConfig{}, fmt.Errorf("MQTT_USERNAME and MQTT_PASSWORD must be configured together")
	}
	if mode == productionMode {
		if username == "" || password == "" {
			return MQTTClientConfig{}, fmt.Errorf("MQTT_USERNAME and MQTT_PASSWORD are required in production")
		}
		if !tlsEnabled {
			return MQTTClientConfig{}, fmt.Errorf("MQTT_BROKER must use ssl:// in production")
		}
	}

	config := MQTTClientConfig{
		Broker:   broker,
		Username: username,
		Password: password,
	}
	if tlsEnabled {
		tlsConfig := &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: parsed.Hostname(),
		}
		if caFile := strings.TrimSpace(os.Getenv("MQTT_CA_CERT")); caFile != "" {
			certificates, err := os.ReadFile(caFile)
			if err != nil {
				return MQTTClientConfig{}, fmt.Errorf("MQTT_CA_CERT could not be read")
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(certificates) {
				return MQTTClientConfig{}, fmt.Errorf("MQTT_CA_CERT does not contain a valid certificate")
			}
			tlsConfig.RootCAs = roots
		}

		clientCert := strings.TrimSpace(os.Getenv("MQTT_CLIENT_CERT"))
		clientKey := strings.TrimSpace(os.Getenv("MQTT_CLIENT_KEY"))
		if (clientCert == "") != (clientKey == "") {
			return MQTTClientConfig{}, fmt.Errorf("MQTT_CLIENT_CERT and MQTT_CLIENT_KEY must be configured together")
		}
		if clientCert != "" {
			certificate, err := tls.LoadX509KeyPair(clientCert, clientKey)
			if err != nil {
				return MQTTClientConfig{}, fmt.Errorf("MQTT client certificate or key is invalid")
			}
			tlsConfig.Certificates = []tls.Certificate{certificate}
		}
		config.TLS = tlsConfig
	}

	return config, nil
}

func safeURLForLog(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "[invalid URL]"
	}
	return parsed.Scheme + "://" + parsed.Host
}

func withoutRequestURL(err error) error {
	var requestError *url.Error
	if errors.As(err, &requestError) {
		return requestError.Err
	}
	return err
}

func validateCredentialFreeURL(parsed *url.URL) error {
	if parsed.User != nil {
		return fmt.Errorf("URL credentials must be configured through environment secrets")
	}

	for key := range parsed.Query() {
		switch strings.ToLower(key) {
		case "access_token", "api_key", "auth", "authorization", "password", "secret", "token":
			return fmt.Errorf("credential-bearing URL query parameters are not allowed")
		}
	}

	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateURLPort(parsed *url.URL) error {
	port := parsed.Port()
	if port == "" {
		return nil
	}
	value, err := strconv.Atoi(port)
	if err != nil || value < 1 || value > 65535 {
		return fmt.Errorf("URL port must be between 1 and 65535")
	}
	return nil
}

func validateInfluxTransport(baseURL string, mode runtimeMode) error {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("INFLUXDB3_URL must be a valid HTTP(S) URL")
	}
	if mode == productionMode && parsed.Scheme != "https" {
		return fmt.Errorf("INFLUXDB3_URL must use https in production")
	}
	return nil
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func withRequestBodyLimit(maxBytes int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			if int64(len(body)) > maxBytes {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			if len(body) != 0 {
				writeJSONError(w, http.StatusBadRequest, "request body is not supported")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
