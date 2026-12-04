package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRequiredInfluxTokenRejectsMissingAndEmptyValues(t *testing.T) {
	for _, value := range []string{"", "   "} {
		t.Run("empty", func(t *testing.T) {
			t.Setenv("INFLUXDB3_TOKEN", value)
			if _, err := requiredInfluxToken(developmentMode); err == nil {
				t.Fatal("expected missing InfluxDB token to fail")
			}
		})
	}

	t.Setenv("INFLUXDB3_TOKEN", "local-test-token")
	if got, err := requiredInfluxToken(developmentMode); err != nil || got != "local-test-token" {
		t.Fatalf("requiredInfluxToken() = %q, %v", got, err)
	}

	t.Setenv("INFLUXDB3_TOKEN", strings.Repeat("x", 40))
	if _, err := requiredInfluxToken(productionMode); err != nil {
		t.Fatalf("valid production InfluxDB token rejected: %v", err)
	}
	t.Setenv("INFLUXDB3_TOKEN", "your_"+strings.Repeat("x", 40))
	if _, err := requiredInfluxToken(productionMode); err == nil {
		t.Fatal("expected placeholder InfluxDB token to fail")
	}
}

func TestInfluxTransportRequiresHTTPSInProduction(t *testing.T) {
	if err := validateInfluxTransport("http://localhost:8181", developmentMode); err != nil {
		t.Fatalf("local development HTTP endpoint rejected: %v", err)
	}
	if err := validateInfluxTransport("http://influx.example", productionMode); err == nil {
		t.Fatal("expected production HTTP endpoint to be rejected")
	}
	if err := validateInfluxTransport("https://influx.example", productionMode); err != nil {
		t.Fatalf("production HTTPS endpoint rejected: %v", err)
	}
}

func TestProductionConfigurationRequiresDistinctSecrets(t *testing.T) {
	t.Setenv("INGESTION_API_TOKEN", "")
	t.Setenv("INGESTION_PROXY_AUTH_TOKEN", "")
	if _, err := serviceAuthConfigFromEnv(productionMode); err == nil {
		t.Fatal("expected missing production credentials to fail")
	}

	t.Setenv("INGESTION_API_TOKEN", strings.Repeat("a", 40))
	t.Setenv("INGESTION_PROXY_AUTH_TOKEN", strings.Repeat("a", 40))
	if _, err := serviceAuthConfigFromEnv(productionMode); err == nil {
		t.Fatal("expected identical service credentials to fail")
	}

	t.Setenv("INGESTION_PROXY_AUTH_TOKEN", strings.Repeat("b", 40))
	config, err := serviceAuthConfigFromEnv(productionMode)
	if err != nil {
		t.Fatalf("serviceAuthConfigFromEnv() error = %v", err)
	}
	if !config.required {
		t.Fatal("production authentication must be required")
	}
}

func TestProductionInferenceRequiresSecretAndSecureRemoteEndpoint(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("XMODEL_INFERENCE_ENABLED", "true")
	t.Setenv("XMODEL_API_TOKEN", "")
	t.Setenv("XMODEL_PREDICT_URL", "https://xmodel.example/predict")
	if _, err := inferenceConfigFromEnv(); err == nil {
		t.Fatal("expected missing production XModel secret to fail")
	}

	t.Setenv("XMODEL_API_TOKEN", strings.Repeat("x", 40))
	t.Setenv("XMODEL_PREDICT_URL", "http://xmodel.example/predict")
	if _, err := inferenceConfigFromEnv(); err == nil {
		t.Fatal("expected insecure remote XModel URL to fail")
	}

	t.Setenv("XMODEL_PREDICT_URL", "https://xmodel.example/predict")
	if _, err := inferenceConfigFromEnv(); err != nil {
		t.Fatalf("secure XModel configuration failed: %v", err)
	}
}

func TestMQTTConfigurationRequiresProductionCredentialsAndTLS(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("MQTT_BROKER", "tcp://broker.example:1883")
	t.Setenv("MQTT_USERNAME", "")
	t.Setenv("MQTT_PASSWORD", "")
	if _, err := mqttClientConfigFromEnv(productionMode); err == nil {
		t.Fatal("expected an insecure production broker configuration to fail")
	}

	t.Setenv("MQTT_BROKER", "ssl://broker.example:8883")
	if _, err := mqttClientConfigFromEnv(productionMode); err == nil {
		t.Fatal("expected missing production MQTT credentials to fail")
	}

	t.Setenv("MQTT_USERNAME", "ingestion")
	t.Setenv("MQTT_PASSWORD", "configured-out-of-band")
	t.Setenv("MQTT_TLS", "true")
	config, err := mqttClientConfigFromEnv(productionMode)
	if err != nil {
		t.Fatalf("mqttClientConfigFromEnv() error = %v", err)
	}
	if config.TLS == nil || config.TLS.MinVersion != tls.VersionTLS12 {
		t.Fatalf("TLS configuration = %#v", config.TLS)
	}
	if config.TLS.InsecureSkipVerify {
		t.Fatal("TLS certificate verification must remain enabled")
	}
}

func TestMQTTConfigurationRejectsCredentialBearingBrokerURL(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("MQTT_BROKER", "tcp://user:password@localhost:1883")
	if _, err := mqttClientConfigFromEnv(developmentMode); err == nil {
		t.Fatal("expected credentials in broker URL to be rejected")
	}

	t.Setenv("MQTT_BROKER", "tcp://localhost:70000")
	if _, err := mqttClientConfigFromEnv(developmentMode); err == nil {
		t.Fatal("expected an out-of-range MQTT port to be rejected")
	}
}

func TestProductionOriginsAreExplicitAndExact(t *testing.T) {
	if _, err := parseConfiguredOrigins("", productionMode); err == nil {
		t.Fatal("expected production origins to be required")
	}
	if _, err := parseConfiguredOrigins("*", developmentMode); err == nil {
		t.Fatal("expected wildcard origins to be rejected")
	}

	origins, err := parseConfiguredOrigins(
		"https://dashboard.example",
		productionMode,
	)
	if err != nil {
		t.Fatalf("parseConfiguredOrigins() error = %v", err)
	}
	if !isOriginAllowed("https://dashboard.example", origins) {
		t.Fatal("configured origin was not accepted")
	}
	if isOriginAllowed("https://other.example", origins) {
		t.Fatal("unconfigured origin was accepted")
	}
}

func TestServiceAuthenticationAndHTTPRouteAccess(t *testing.T) {
	hub := NewHub()
	hub.allowedOrigins = parseAllowedOrigins("https://dashboard.example")
	auth := serviceAuthConfig{
		required:   true,
		apiToken:   strings.Repeat("a", 40),
		proxyToken: strings.Repeat("b", 40),
	}
	hub.auth = auth
	handler := newHTTPHandler(hub, auth)

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/health", nil))
	if health.Code != http.StatusOK || health.Body.String() != "ok" {
		t.Fatalf("health response = %d %q", health.Code, health.Body.String())
	}

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(
		unauthorized,
		httptest.NewRequest(http.MethodGet, "/api/scooters", nil),
	)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized API status = %d", unauthorized.Code)
	}
	if strings.Contains(unauthorized.Body.String(), auth.apiToken) ||
		strings.Contains(unauthorized.Body.String(), auth.proxyToken) {
		t.Fatal("authentication error exposed a credential")
	}

	request := httptest.NewRequest(http.MethodGet, "/api/scooters", nil)
	request.Header.Set("Authorization", "Bearer "+auth.apiToken)
	permitted := httptest.NewRecorder()
	handler.ServeHTTP(permitted, request)
	if permitted.Code != http.StatusOK || !strings.Contains(permitted.Body.String(), "[]") {
		t.Fatalf("authenticated API response = %d %q", permitted.Code, permitted.Body.String())
	}

	proxyRequest := httptest.NewRequest(http.MethodGet, "/api/scooters", nil)
	proxyRequest.Header.Set(proxyAuthHeader, auth.proxyToken)
	proxyRequest.Header.Set(proxyUserHeader, "dashboard-user")
	proxyPermitted := httptest.NewRecorder()
	handler.ServeHTTP(proxyPermitted, proxyRequest)
	if proxyPermitted.Code != http.StatusOK {
		t.Fatalf("trusted proxy API status = %d", proxyPermitted.Code)
	}

	forbidden := httptest.NewRecorder()
	forbiddenRequest := httptest.NewRequest(http.MethodGet, "/api/scooters", nil)
	forbiddenRequest.Header.Set("Origin", "https://untrusted.example")
	forbiddenRequest.Header.Set("Authorization", "Bearer "+auth.apiToken)
	handler.ServeHTTP(forbidden, forbiddenRequest)
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("untrusted origin status = %d", forbidden.Code)
	}

	largeBody := httptest.NewRecorder()
	largeRequest := httptest.NewRequest(
		http.MethodGet,
		"/health",
		strings.NewReader(strings.Repeat("x", (1<<20)+1)),
	)
	handler.ServeHTTP(largeBody, largeRequest)
	if largeBody.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status = %d", largeBody.Code)
	}
}

func TestWebSocketRequiresOriginAndAuthentication(t *testing.T) {
	hub := NewHub()
	auth := serviceAuthConfig{
		required: true,
		apiToken: strings.Repeat("a", 40),
	}
	hub.auth = auth
	server := httptest.NewServer(newHTTPHandler(hub, auth))
	hub.allowedOrigins = parseAllowedOrigins(server.URL)
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"

	unauthorizedHeaders := http.Header{"Origin": []string{server.URL}}
	_, response, err := websocket.DefaultDialer.Dial(wsURL, unauthorizedHeaders)
	if err == nil {
		t.Fatal("unauthenticated WebSocket connection succeeded")
	}
	if response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated WebSocket response = %#v", response)
	}

	invalidOriginHeaders := http.Header{
		"Origin":        []string{"https://untrusted.example"},
		"Authorization": []string{"Bearer " + auth.apiToken},
	}
	_, response, err = websocket.DefaultDialer.Dial(wsURL, invalidOriginHeaders)
	if err == nil {
		t.Fatal("WebSocket connection from invalid origin succeeded")
	}
	if response == nil || response.StatusCode != http.StatusForbidden {
		t.Fatalf("invalid-origin WebSocket response = %#v", response)
	}

	authorizedHeaders := http.Header{
		"Origin":        []string{server.URL},
		"Authorization": []string{"Bearer " + auth.apiToken},
	}
	connection, _, err := websocket.DefaultDialer.Dial(wsURL, authorizedHeaders)
	if err != nil {
		t.Fatalf("authorized WebSocket connection failed: %v", err)
	}
	_ = connection.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.Shutdown(ctx); err != nil {
		t.Fatalf("WebSocket hub shutdown: %v", err)
	}
}

func TestCredentialBearingURLsAreRejectedAndRedacted(t *testing.T) {
	credentialURL := "https://user:password@example.test/path?token=secret"
	if _, err := influxWriteEndpoint(credentialURL, "telemetry"); err == nil {
		t.Fatal("expected credential-bearing InfluxDB URL to be rejected")
	} else if strings.Contains(err.Error(), "password") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("URL validation error exposed credentials: %v", err)
	}

	redacted, err := url.Parse(safeURLForLog(credentialURL))
	if err != nil {
		t.Fatalf("safeURLForLog returned invalid URL: %v", err)
	}
	if redacted.User != nil || redacted.RawQuery != "" ||
		strings.Contains(safeURLForLog(credentialURL), "secret") {
		t.Fatalf("safe URL still contains credential material: %q", redacted.String())
	}
	if got, want := safeURLForLog(credentialURL), "https://example.test"; got != want {
		t.Fatalf("safeURLForLog() = %q, want origin-only %q", got, want)
	}
}

func TestRequestErrorsDoNotExposeCredentialBearingURLs(t *testing.T) {
	requestErr := &url.Error{
		Op:  "Get",
		URL: "https://service.example/path?signature=sensitive-value",
		Err: errors.New("connection failed"),
	}
	got := withoutRequestURL(requestErr)
	if got.Error() != "connection failed" {
		t.Fatalf("withoutRequestURL() = %q, want sanitized underlying error", got)
	}
}

func TestInfluxWriteErrorsDoNotExposeResponseBodiesOrTokens(t *testing.T) {
	const responseSecret = "sensitive-server-error-detail"
	server := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		_ *http.Request,
	) {
		http.Error(w, responseSecret, http.StatusInternalServerError)
	}))
	defer server.Close()

	const token = "local-test-influx-token"
	err := writeBatch(server.Client(), server.URL, token, []Telemetry{validTelemetry()})
	if err == nil {
		t.Fatal("expected InfluxDB write to fail")
	}
	if strings.Contains(err.Error(), responseSecret) || strings.Contains(err.Error(), token) {
		t.Fatalf("InfluxDB write error exposed sensitive data: %v", err)
	}
}
