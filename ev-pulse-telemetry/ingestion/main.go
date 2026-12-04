package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/gorilla/websocket"
	"github.com/joho/godotenv"
)

type Telemetry struct {
	ScooterID      string    `json:"scooter_id"`
	Timestamp      time.Time `json:"timestamp"`
	BatteryTempC   float64   `json:"battery_temp_c"`
	BatteryVoltage float64   `json:"battery_voltage"`
	MotorRPM       float64   `json:"motor_rpm"`
	OdometerKM     float64   `json:"odometer_km"`
	Status         string    `json:"status"`
}

type Hub struct {
	mu      sync.RWMutex
	latest  map[string]Telemetry
	clients map[*websocket.Conn]struct{}
}

func NewHub() *Hub {
	return &Hub{latest: map[string]Telemetry{}, clients: map[*websocket.Conn]struct{}{}}
}

func (h *Hub) Snapshot() []Telemetry {
	h.mu.RLock()
	defer h.mu.RUnlock()

	items := make([]Telemetry, 0, len(h.latest))
	for _, item := range h.latest {
		items = append(items, item)
	}
	return items
}

func (h *Hub) Broadcast(t Telemetry) {
	h.mu.Lock()
	h.latest[t.ScooterID] = t
	for client := range h.clients {
		if err := client.WriteJSON(t); err != nil {
			client.Close()
			delete(h.clients, client)
		}
	}
	h.mu.Unlock()
}

func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("websocket upgrade failed: %v", err)
		return
	}

	h.mu.Lock()
	h.clients[conn] = struct{}{}
	h.mu.Unlock()

	for _, item := range h.Snapshot() {
		_ = conn.WriteJSON(item)
	}
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func getenvFloat(key string, fallback float64) float64 {
	value, err := strconv.ParseFloat(os.Getenv(key), 64)
	if err != nil {
		return fallback
	}
	return value
}

func statusFor(t Telemetry, tempWarning float64) string {
	if t.BatteryTempC >= tempWarning+8 || t.BatteryVoltage <= 44 {
		return "urgent"
	}
	if t.BatteryTempC >= tempWarning || t.BatteryVoltage <= 47 {
		return "warning"
	}
	return "nominal"
}

func escapeTag(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, ` `, `\ `)
	value = strings.ReplaceAll(value, `,`, `\,`)
	value = strings.ReplaceAll(value, `=`, `\=`)
	return value
}

func lineProtocol(t Telemetry) string {
	return fmt.Sprintf(
		"scooter_telemetry,scooter_id=%s,status=%s battery_temp_c=%f,battery_voltage=%f,motor_rpm=%f,odometer_km=%f %d",
		escapeTag(t.ScooterID),
		escapeTag(t.Status),
		t.BatteryTempC,
		t.BatteryVoltage,
		t.MotorRPM,
		t.OdometerKM,
		t.Timestamp.UnixNano(),
	)
}

func parseTelemetry(payload []byte, tempWarning float64) (Telemetry, error) {
	var t Telemetry
	if err := json.Unmarshal(payload, &t); err != nil {
		return t, err
	}
	t.Status = statusFor(t, tempWarning)
	return t, nil
}

func writePoint(client *http.Client, endpoint, token string, t Telemetry) error {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewBufferString(lineProtocol(t)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("influxdb3 write returned %s", resp.Status)
	}
	return nil
}

func influxWriteEndpoint(baseURL, database string) string {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		log.Fatalf("invalid INFLUXDB3_URL: %v", err)
	}
	parsed.Path = "/api/v3/write_lp"
	query := parsed.Query()
	query.Set("db", database)
	query.Set("precision", "nanosecond")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func main() {
	_ = godotenv.Load("../../.env", "../.env", ".env")

	mqttBroker := getenv("MQTT_BROKER", "tcp://localhost:1883")
	mqttTopic := getenv("MQTT_TOPIC", "evpulse/telemetry/+")
	httpAddr := getenv("INGESTION_HTTP_ADDR", ":8080")
	tempWarning := getenvFloat("TEMP_WARNING_C", 50)

	influxURL := getenv("INFLUXDB3_URL", "http://localhost:8181")
	influxToken := getenv("INFLUXDB3_TOKEN", "evpulse-dev-token")
	influxDatabase := getenv("INFLUXDB3_DATABASE", "telemetry")

	hub := NewHub()
	influxEndpoint := influxWriteEndpoint(influxURL, influxDatabase)
	influxHTTPClient := &http.Client{Timeout: 5 * time.Second}

	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	http.HandleFunc("/api/scooters", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hub.Snapshot())
	})
	http.HandleFunc("/ws", hub.ServeWS)

	go func() {
		log.Printf("http listening on %s", httpAddr)
		if err := http.ListenAndServe(httpAddr, nil); err != nil {
			log.Fatalf("http server stopped: %v", err)
		}
	}()

	messageHandler := func(client mqtt.Client, msg mqtt.Message) {
		t, err := parseTelemetry(msg.Payload(), tempWarning)
		if err != nil {
			log.Printf("invalid telemetry on %s: %v", msg.Topic(), err)
			return
		}
		if err := writePoint(influxHTTPClient, influxEndpoint, influxToken, t); err != nil {
			log.Printf("influx write failed for %s: %v", t.ScooterID, err)
			return
		}
		if t.Status != "nominal" {
			log.Printf("safety alert scooter=%s status=%s temp=%.2fC voltage=%.2fV", t.ScooterID, t.Status, t.BatteryTempC, t.BatteryVoltage)
		}
		hub.Broadcast(t)
	}

	options := mqtt.NewClientOptions().
		AddBroker(mqttBroker).
		SetClientID("evpulse-ingestion").
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetDefaultPublishHandler(messageHandler)

	client := mqtt.NewClient(options)
	if token := client.Connect(); token.Wait() && token.Error() != nil {
		log.Fatalf("mqtt connect failed: %v", token.Error())
	}
	if token := client.Subscribe(mqttTopic, 1, messageHandler); token.Wait() && token.Error() != nil {
		log.Fatalf("mqtt subscribe failed: %v", token.Error())
	}
	log.Printf("subscribed to %s via %s", mqttTopic, mqttBroker)

	select {}
}
