package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/gorilla/websocket"
	"github.com/joho/godotenv"
)

// ============================================================
// 1. TELEMETRY MODEL
// ============================================================

type Telemetry struct {
	ScooterID          string     `json:"scooter_id"`
	Timestamp          time.Time  `json:"timestamp"`
	BatteryTempC       float64    `json:"battery_temp_c"`
	BatteryVoltage     float64    `json:"battery_voltage"`
	MotorRPM           float64    `json:"motor_rpm"`
	OdometerKM         float64    `json:"odometer_km"`
	MotorTemperature   *float64   `json:"Motor_Temperature,omitempty"`
	BatteryTemperature *float64   `json:"Battery_Temperature,omitempty"`
	MotorVibration     *float64   `json:"Motor_Vibration,omitempty"`
	SoH                *float64   `json:"SoH,omitempty"`
	PowerConsumption   *float64   `json:"Power_Consumption,omitempty"`
	LoadWeight         *float64   `json:"Load_Weight,omitempty"`
	MotorTorque        *float64   `json:"Motor_Torque,omitempty"`
	BrakePadWear       *float64   `json:"Brake_Pad_Wear,omitempty"`
	ModelTimestamp     *time.Time `json:"model_timestamp,omitempty"`
	DataSource         *string    `json:"data_source,omitempty"`
	Status             string     `json:"status"`
	DataState          string     `json:"data_state"`
}

const modelHistoryLimit = 400

type ModelHistoryManager struct {
	mu       sync.RWMutex
	readings map[string][]Telemetry
}

func NewModelHistoryManager() *ModelHistoryManager {
	return &ModelHistoryManager{
		readings: make(map[string][]Telemetry),
	}
}

func (m *ModelHistoryManager) Add(t Telemetry) bool {
	if !validModelReading(t) {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	readings := m.readings[t.ScooterID]
	for _, reading := range readings {
		if reading.ModelTimestamp.Equal(*t.ModelTimestamp) {
			return false
		}
	}

	if len(readings) > 0 &&
		t.ModelTimestamp.Before(*readings[0].ModelTimestamp) {
		return false
	}

	if len(readings) == modelHistoryLimit &&
		t.ModelTimestamp.After(*readings[0].ModelTimestamp) &&
		t.ModelTimestamp.Before(*readings[1].ModelTimestamp) {
		return false
	}

	readings = append(readings, cloneTelemetry(t))
	sort.Slice(readings, func(i, j int) bool {
		return readings[i].ModelTimestamp.Before(*readings[j].ModelTimestamp)
	})

	if len(readings) > modelHistoryLimit {
		retained := make([]Telemetry, 0, modelHistoryLimit)
		retained = append(retained, readings[0])
		retained = append(retained, readings[len(readings)-modelHistoryLimit+1:]...)
		readings = retained
	}

	m.readings[t.ScooterID] = readings
	return true
}

func (m *ModelHistoryManager) Restore(items []Telemetry) {
	ordered := append([]Telemetry(nil), items...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].ScooterID != ordered[j].ScooterID {
			return ordered[i].ScooterID < ordered[j].ScooterID
		}
		if ordered[i].ModelTimestamp == nil {
			return ordered[j].ModelTimestamp != nil
		}
		if ordered[j].ModelTimestamp == nil {
			return false
		}
		return ordered[i].ModelTimestamp.Before(*ordered[j].ModelTimestamp)
	})

	for _, item := range ordered {
		m.Add(item)
	}
}

func (m *ModelHistoryManager) Readings(scooterID string) []Telemetry {
	m.mu.RLock()
	defer m.mu.RUnlock()

	readings := m.readings[scooterID]
	snapshot := make([]Telemetry, len(readings))
	for i, reading := range readings {
		snapshot[i] = cloneTelemetry(reading)
	}
	return snapshot
}

func (m *ModelHistoryManager) Count(scooterID string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.readings[scooterID])
}

type HealthThresholds struct {
	TempWarningC     float64
	TempCriticalC    float64
	VoltageWarningV  float64
	VoltageCriticalV float64
}

func defaultHealthThresholds() HealthThresholds {
	return HealthThresholds{
		TempWarningC:     50,
		TempCriticalC:    58,
		VoltageWarningV:  47,
		VoltageCriticalV: 44,
	}
}

func (h HealthThresholds) validate() error {
	if math.IsNaN(h.TempWarningC) ||
		math.IsInf(h.TempWarningC, 0) ||
		math.IsNaN(h.TempCriticalC) ||
		math.IsInf(h.TempCriticalC, 0) ||
		h.TempWarningC >= h.TempCriticalC {
		return fmt.Errorf("invalid temperature thresholds")
	}

	if math.IsNaN(h.VoltageWarningV) ||
		math.IsInf(h.VoltageWarningV, 0) ||
		math.IsNaN(h.VoltageCriticalV) ||
		math.IsInf(h.VoltageCriticalV, 0) ||
		h.VoltageCriticalV >= h.VoltageWarningV {
		return fmt.Errorf("invalid voltage thresholds")
	}

	return nil
}

// ============================================================
// 2. WEBSOCKET CLIENT
// ============================================================

const (
	clientSendBuffer = 64
	writeWait        = 10 * time.Second

	defaultPongWait     = 60 * time.Second
	defaultPingInterval = 30 * time.Second
)

type Client struct {
	conn                 *websocket.Conn
	send                 chan Telemetry
	predictionSend       chan PredictionEvent
	maintenanceAlertSend chan MaintenanceAlertEvent
	done                 chan struct{}
	closeOnce            sync.Once
}

func (c *Client) shutdown() {
	c.closeOnce.Do(func() {
		close(c.done)

		if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}

// ============================================================
// 3. WEBSOCKET HUB
// ============================================================

type Hub struct {
	mu             sync.RWMutex
	latest         map[string]Telemetry
	clients        map[*Client]struct{}
	closing        bool
	clientsWG      sync.WaitGroup
	pingInterval   time.Duration
	pongWait       time.Duration
	allowedOrigins map[string]struct{}
	auth           serviceAuthConfig
}

func (h *Hub) Shutdown(ctx context.Context) error {
	h.mu.Lock()

	// Prevent new WebSocket registrations.
	h.closing = true

	clients := make([]*Client, 0, len(h.clients))

	// Remove all registered clients from the Hub.
	for client := range h.clients {
		clients = append(clients, client)
		delete(h.clients, client)
	}

	h.mu.Unlock()

	// Close connections outside the Hub lock.
	for _, client := range clients {
		client.shutdown()
	}

	// Wait for both pumps of every registered client.
	done := make(chan struct{})

	go func() {
		h.clientsWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil

	case <-ctx.Done():
		return ctx.Err()
	}
}
func NewHub() *Hub {
	return &Hub{
		latest:         make(map[string]Telemetry),
		clients:        make(map[*Client]struct{}),
		pingInterval:   defaultPingInterval,
		pongWait:       defaultPongWait,
		allowedOrigins: make(map[string]struct{}),
	}
}

// Restore loads persisted vehicle state without broadcasting it.
func (h *Hub) Restore(items []Telemetry) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, item := range items {
		current, exists := h.latest[item.ScooterID]

		if !exists || item.Timestamp.After(current.Timestamp) {
			item.DataState = "stale"
			h.latest[item.ScooterID] = item
		}
	}
}

// Snapshot returns the latest telemetry for every scooter.
func (h *Hub) Snapshot() []Telemetry {
	h.mu.RLock()
	defer h.mu.RUnlock()

	items := make([]Telemetry, 0, len(h.latest))

	for _, item := range h.latest {
		items = append(items, item)
	}

	return items
}

// Broadcast updates the latest state and queues telemetry
// for connected clients without performing network writes.
// Broadcast updates the latest state and queues telemetry
// for connected clients without performing network writes.
func (h *Hub) Broadcast(t Telemetry) {
	var slowClients []*Client

	h.mu.Lock()

	current, exists := h.latest[t.ScooterID]

	// Reject duplicate or older telemetry.
	if exists && !t.Timestamp.After(current.Timestamp) {
		h.mu.Unlock()
		return
	}

	// Mark newly received telemetry as live.
	t.DataState = "live"

	h.latest[t.ScooterID] = t

	for client := range h.clients {
		select {
		case client.send <- t:
			// Telemetry successfully queued.

		default:
			// Queue is full. Remove the slow client.
			delete(h.clients, client)
			slowClients = append(slowClients, client)
		}
	}

	h.mu.Unlock()

	// Close slow clients outside the Hub lock.
	for _, client := range slowClients {
		client.shutdown()
	}
}

// BroadcastPrediction queues a persisted prediction without changing telemetry
// snapshots or writing to client connections while holding the Hub lock.
func (h *Hub) BroadcastPrediction(event PredictionEvent) int {
	var slowClients []*Client

	h.mu.Lock()
	for client := range h.clients {
		select {
		case client.predictionSend <- event:
		default:
			delete(h.clients, client)
			slowClients = append(slowClients, client)
		}
	}
	h.mu.Unlock()

	for _, client := range slowClients {
		client.shutdown()
	}
	return len(slowClients)
}

func (h *Hub) BroadcastMaintenanceAlert(event MaintenanceAlertEvent) int {
	var slowClients []*Client

	h.mu.Lock()
	for client := range h.clients {
		select {
		case client.maintenanceAlertSend <- event:
		default:
			delete(h.clients, client)
			slowClients = append(slowClients, client)
		}
	}
	h.mu.Unlock()

	for _, client := range slowClients {
		client.shutdown()
	}
	return len(slowClients)
}

func persistAndBroadcastPrediction(
	ctx context.Context,
	persister *PredictionPersister,
	hub *Hub,
	result PredictionResult,
) (bool, int, error) {
	written, err := persister.PersistWithOutcome(ctx, result)
	if err != nil || !written {
		return written, 0, err
	}

	return true, hub.BroadcastPrediction(newPredictionEvent(result)), nil
}

// removeClient unregisters and shuts down a client safely.
func (h *Hub) removeClient(client *Client) {
	h.mu.Lock()
	delete(h.clients, client)
	h.mu.Unlock()

	client.shutdown()
}

// ============================================================
// 4. WEBSOCKET WRITE PUMP
// ============================================================

// writePump is the ONLY application goroutine that writes
// data messages to a particular WebSocket connection.

func (h *Hub) writePump(
	client *Client,
	initialSnapshot []Telemetry,
) {
	defer h.clientsWG.Done()
	ticker := time.NewTicker(h.pingInterval)
	defer ticker.Stop()

	defer h.removeClient(client)

	// Send initial snapshot before live telemetry.
	for _, item := range initialSnapshot {
		if err := client.conn.SetWriteDeadline(
			time.Now().Add(writeWait),
		); err != nil {
			return
		}

		if err := client.conn.WriteJSON(item); err != nil {
			return
		}
	}

	// Process live telemetry and heartbeat messages.
	for {
		select {
		case <-client.done:
			return

		case item := <-client.send:
			if err := client.conn.SetWriteDeadline(
				time.Now().Add(writeWait),
			); err != nil {
				return
			}

			if err := client.conn.WriteJSON(item); err != nil {
				return
			}

		case event := <-client.predictionSend:
			if err := client.conn.SetWriteDeadline(
				time.Now().Add(writeWait),
			); err != nil {
				return
			}

			if err := client.conn.WriteJSON(event); err != nil {
				return
			}

		case event := <-client.maintenanceAlertSend:
			if err := client.conn.SetWriteDeadline(
				time.Now().Add(writeWait),
			); err != nil {
				return
			}

			if err := client.conn.WriteJSON(event); err != nil {
				return
			}

		case <-ticker.C:
			if err := client.conn.SetWriteDeadline(
				time.Now().Add(writeWait),
			); err != nil {
				return
			}

			if err := client.conn.WriteMessage(
				websocket.PingMessage,
				nil,
			); err != nil {
				return
			}
		}
	}
}

// ============================================================
// 5. WEBSOCKET READ PUMP
// ============================================================

// readPump monitors client disconnection and processes
// WebSocket control frames.

func (h *Hub) readPump(client *Client) {
	defer h.removeClient(client)
	defer h.clientsWG.Done()
	// Bound inbound frames; this endpoint only needs control-frame traffic.
	client.conn.SetReadLimit(512)

	// Set the initial deadline for receiving messages or Pong.
	if err := client.conn.SetReadDeadline(
		time.Now().Add(h.pongWait),
	); err != nil {
		return
	}

	// Every valid Pong extends the read deadline.
	client.conn.SetPongHandler(func(string) error {
		return client.conn.SetReadDeadline(
			time.Now().Add(h.pongWait),
		)
	})

	for {
		if _, _, err := client.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// ============================================================
// 6. WEBSOCKET HANDLER
// ============================================================

func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	if !h.auth.authorized(r) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	origin := r.Header.Get("Origin")
	if origin == "" || !isOriginAllowed(origin, h.allowedOrigins) {
		writeJSONError(w, http.StatusForbidden, "origin not allowed")
		return
	}

	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if origin == "" {
				return false
			}

			return isOriginAllowed(origin, h.allowedOrigins)
		},
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("websocket upgrade failed")
		return
	}

	client := &Client{
		conn:                 conn,
		send:                 make(chan Telemetry, clientSendBuffer),
		predictionSend:       make(chan PredictionEvent, clientSendBuffer),
		maintenanceAlertSend: make(chan MaintenanceAlertEvent, clientSendBuffer),
		done:                 make(chan struct{}),
	}

	// Snapshot capture and client registration are atomic
	// relative to Broadcast().
	h.mu.Lock()

	// Reject connections if shutdown has started.
	if h.closing {
		h.mu.Unlock()
		_ = conn.Close()
		return
	}

	// Snapshot capture and registration are atomic
	// relative to Broadcast().
	initialSnapshot := make([]Telemetry, 0, len(h.latest))
	for _, item := range h.latest {
		initialSnapshot = append(initialSnapshot, item)
	}

	h.clients[client] = struct{}{}

	// Register both pumps before releasing the lock.
	// Shutdown cannot begin waiting before these Add calls.
	h.clientsWG.Add(2)

	h.mu.Unlock()

	// Separate reader and single writer goroutines.
	go h.writePump(client, initialSnapshot)
	go h.readPump(client)
}

// ============================================================
// 7. ENVIRONMENT CONFIGURATION
// ============================================================

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}

	return fallback
}

func getenvFloat(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}

	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		log.Fatalf("invalid numeric environment variable %s=%q", key, raw)
	}

	return value
}

// ============================================================
// 8. WEBSOCKET / CORS ORIGIN CONFIGURATION
// ============================================================

func parseAllowedOrigins(value string) map[string]struct{} {
	origins := make(map[string]struct{})

	for _, origin := range strings.Split(value, ",") {
		origin = strings.TrimSpace(origin)

		if origin == "" {
			continue
		}

		origins[origin] = struct{}{}
	}

	return origins
}

func isOriginAllowed(
	origin string,
	allowedOrigins map[string]struct{},
) bool {
	_, allowed := allowedOrigins[origin]
	return allowed
}

func withCORS(
	allowedOrigins map[string]struct{},
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")

		origin := r.Header.Get("Origin")
		allowed := origin != "" && isOriginAllowed(origin, allowedOrigins)

		if origin != "" && !allowed {
			writeJSONError(w, http.StatusForbidden, "origin not allowed")
			return
		}

		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		}

		if r.Method == http.MethodOptions {
			if !allowed {
				writeJSONError(w, http.StatusForbidden, "origin not allowed")
				return
			}

			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// ============================================================
// 9. TELEMETRY STATUS
// ============================================================

func statusFor(t Telemetry, thresholds HealthThresholds) string {
	if t.BatteryTempC >= thresholds.TempCriticalC ||
		t.BatteryVoltage <= thresholds.VoltageCriticalV {
		return "urgent"
	}

	if t.BatteryTempC >= thresholds.TempWarningC ||
		t.BatteryVoltage <= thresholds.VoltageWarningV {
		return "warning"
	}

	return "nominal"
}

// ============================================================
// 10. INFLUXDB LINE PROTOCOL
// ============================================================

func escapeTag(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, ` `, `\ `)
	value = strings.ReplaceAll(value, `,`, `\,`)
	value = strings.ReplaceAll(value, `=`, `\=`)

	return value
}

func lineProtocol(t Telemetry) string {
	fields := []string{
		fmt.Sprintf(
			"battery_temp_c=%f,battery_voltage=%f,motor_rpm=%f,odometer_km=%f",
			t.BatteryTempC,
			t.BatteryVoltage,
			t.MotorRPM,
			t.OdometerKM,
		),
	}

	measurements := []struct {
		name  string
		value *float64
	}{
		{"Motor_Temperature", t.MotorTemperature},
		{"Battery_Temperature", t.BatteryTemperature},
		{"Motor_Vibration", t.MotorVibration},
		{"SoH", t.SoH},
		{"Power_Consumption", t.PowerConsumption},
		{"Load_Weight", t.LoadWeight},
		{"Motor_Torque", t.MotorTorque},
		{"Brake_Pad_Wear", t.BrakePadWear},
	}
	for _, measurement := range measurements {
		if measurement.value != nil {
			fields = append(fields, fmt.Sprintf(
				"%s=%s",
				measurement.name,
				strconv.FormatFloat(*measurement.value, 'f', -1, 64),
			))
		}
	}
	if t.ModelTimestamp != nil {
		fields = append(fields, fmt.Sprintf(
			`model_timestamp="%s"`,
			escapeFieldString(t.ModelTimestamp.Format(time.RFC3339Nano)),
		))
	}
	if t.DataSource != nil {
		fields = append(fields, fmt.Sprintf(
			`data_source="%s"`,
			escapeFieldString(*t.DataSource),
		))
	}

	return fmt.Sprintf(
		"scooter_telemetry,scooter_id=%s,status=%s %s %d",
		escapeTag(t.ScooterID),
		escapeTag(t.Status),
		strings.Join(fields, ","),
		t.Timestamp.UnixNano(),
	)
}

func escapeFieldString(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return value
}

// ============================================================
// 11. TELEMETRY PARSING AND VALIDATION
// ============================================================

func parseTelemetry(
	payload []byte,
	thresholds HealthThresholds,
) (Telemetry, error) {
	var t Telemetry

	if err := json.Unmarshal(payload, &t); err != nil {
		return t, fmt.Errorf("invalid JSON: %w", err)
	}

	if err := validateTelemetry(t); err != nil {
		return t, fmt.Errorf(
			"telemetry validation failed: %w",
			err,
		)
	}

	t.Status = statusFor(t, thresholds)

	return t, nil
}

func validateTelemetry(t Telemetry) error {
	if strings.TrimSpace(t.ScooterID) == "" {
		return fmt.Errorf("scooter_id is required")
	}
	if t.ScooterID != strings.TrimSpace(t.ScooterID) ||
		strings.IndexFunc(t.ScooterID, func(r rune) bool {
			return r < 0x20 || r == 0x7f
		}) >= 0 {
		return fmt.Errorf("scooter_id contains invalid whitespace or control characters")
	}

	if t.Timestamp.IsZero() {
		return fmt.Errorf("timestamp is required")
	}

	if math.IsNaN(t.BatteryTempC) ||
		math.IsInf(t.BatteryTempC, 0) ||
		t.BatteryTempC < 22 {
		return fmt.Errorf(
			"invalid battery temperature: %.2f",
			t.BatteryTempC,
		)
	}

	if math.IsNaN(t.BatteryVoltage) ||
		math.IsInf(t.BatteryVoltage, 0) ||
		t.BatteryVoltage < 42 {
		return fmt.Errorf(
			"invalid battery voltage: %.2f",
			t.BatteryVoltage,
		)
	}

	if math.IsNaN(t.MotorRPM) ||
		math.IsInf(t.MotorRPM, 0) ||
		t.MotorRPM < 250 {
		return fmt.Errorf(
			"invalid motor RPM: %.2f",
			t.MotorRPM,
		)
	}

	if math.IsNaN(t.OdometerKM) ||
		math.IsInf(t.OdometerKM, 0) ||
		t.OdometerKM < 0 {
		return fmt.Errorf(
			"invalid odometer: %.3f",
			t.OdometerKM,
		)
	}

	if err := validateOptionalModelTelemetry(t); err != nil {
		return err
	}

	return nil
}

// ============================================================
// 12. INFLUXDB HTTP WRITE
// ============================================================

func writeBatchContext(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	token string,
	items []Telemetry,
) error {
	if len(items) == 0 {
		return nil
	}

	var body strings.Builder
	body.Grow(len(items) * 160)

	for i, item := range items {
		if i > 0 {
			body.WriteByte('\n')
		}
		body.WriteString(lineProtocol(item))
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		endpoint,
		strings.NewReader(body.String()),
	)
	if err != nil {
		return fmt.Errorf("create InfluxDB batch request: %w", err)
	}

	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf(
			"execute InfluxDB batch request: %w",
			withoutRequestURL(err),
		)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK ||
		resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("InfluxDB batch write returned %s", resp.Status)
	}

	// Drain successful responses so the HTTP transport can reuse the connection.
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return fmt.Errorf("drain InfluxDB response: %w", err)
	}

	return nil
}

// writeBatch preserves the original helper signature for existing tests/callers.
func writeBatch(
	client *http.Client,
	endpoint string,
	token string,
	items []Telemetry,
) error {
	return writeBatchContext(context.Background(), client, endpoint, token, items)
}

// Compatibility wrapper for existing callers and tests.
func writePoint(
	client *http.Client,
	endpoint string,
	token string,
	t Telemetry,
) error {
	return writeBatch(client, endpoint, token, []Telemetry{t})
}

const (
	telemetryQueueSize = 1000
	maxBatchSize       = 50
	batchFlushInterval = 1 * time.Second
	maxRetryBackoff    = 5 * time.Second
)

type queuedTelemetry struct {
	telemetry  Telemetry
	message    mqtt.Message
	enqueuedAt time.Time
}

func enqueueTelemetry(
	ctx context.Context,
	queue chan<- queuedTelemetry,
	modelHistory *ModelHistoryManager,
	inferenceScheduler *InferenceScheduler,
	telemetry Telemetry,
	message mqtt.Message,
) bool {
	select {
	case queue <- queuedTelemetry{
		telemetry:  telemetry,
		message:    message,
		enqueuedAt: time.Now(),
	}:
		addModelReading(modelHistory, inferenceScheduler, telemetry)
		return true
	case <-ctx.Done():
		return false
	}
}

func addModelReading(
	modelHistory *ModelHistoryManager,
	inferenceScheduler *InferenceScheduler,
	telemetry Telemetry,
) bool {
	if !modelHistory.Add(telemetry) {
		return false
	}
	if inferenceScheduler != nil &&
		modelHistory.Count(telemetry.ScooterID) >= minimumInferenceHistory {
		inferenceScheduler.Schedule(telemetry.ScooterID)
	}
	return true
}

func runBatchWriter(
	ctx context.Context,
	queue <-chan queuedTelemetry,
	client *http.Client,
	endpoint string,
	token string,
	hub *Hub,
	done chan<- struct{},
) {
	defer close(done)

	batch := make([]queuedTelemetry, 0, maxBatchSize)

	flush := func() bool {
		if len(batch) == 0 {
			return true
		}

		items := make([]Telemetry, len(batch))
		for i, item := range batch {
			items[i] = item.telemetry
		}

		backoff := 100 * time.Millisecond
		for {
			err := writeBatchContext(ctx, client, endpoint, token, items)
			if err == nil {
				break
			}

			if ctx.Err() != nil {
				log.Printf(
					"[INFLUX BATCH] shutdown interrupted write; %d messages remain unacknowledged",
					len(batch),
				)
				return false
			}

			log.Printf(
				"[INFLUX BATCH] write failed: %v; retrying in %s",
				err,
				backoff,
			)

			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				log.Printf(
					"[INFLUX BATCH] shutdown interrupted retry; %d messages remain unacknowledged",
					len(batch),
				)
				return false
			}

			if backoff < maxRetryBackoff {
				backoff *= 2
				if backoff > maxRetryBackoff {
					backoff = maxRetryBackoff
				}
			}
		}

		// Persistence succeeded. Only now update the dashboard and ACK MQTT.
		for _, item := range batch {
			if item.telemetry.Status != "nominal" {
				log.Printf(
					"safety alert scooter=%s status=%s temp=%.2fC voltage=%.2fV",
					item.telemetry.ScooterID,
					item.telemetry.Status,
					item.telemetry.BatteryTempC,
					item.telemetry.BatteryVoltage,
				)
			}

			hub.Broadcast(item.telemetry)
			item.message.Ack()
		}

		log.Printf(
			"[INFLUX BATCH] persisted=%d queue_depth=%d",
			len(batch),
			len(queue),
		)

		batch = batch[:0]
		return true
	}

	for {
		// Wait for the first point. The batch timer starts only after data arrives.
		first, ok := func() (queuedTelemetry, bool) {
			select {
			case item, open := <-queue:
				return item, open
			case <-ctx.Done():
				return queuedTelemetry{}, false
			}
		}()
		if !ok {
			return
		}

		batch = append(batch, first)

		// Measure the flush window from enqueue time, not worker-read time.
		// This matters when the worker was busy writing the previous batch.
		remaining := time.Until(first.enqueuedAt.Add(batchFlushInterval))
		if remaining < 0 {
			remaining = 0
		}
		timer := time.NewTimer(remaining)

	collect:
		for len(batch) < maxBatchSize {
			select {
			case item, open := <-queue:
				if !open {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					flush()
					return
				}
				batch = append(batch, item)

			case <-timer.C:
				// The oldest queued point has reached its latency deadline.
				// Drain points already waiting, without extending that deadline.
				for len(batch) < maxBatchSize {
					select {
					case item, open := <-queue:
						if !open {
							flush()
							return
						}
						batch = append(batch, item)
					default:
						break collect
					}
				}
				break collect

			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				// Leave this batch unacknowledged for broker redelivery.
				return
			}
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}

		if !flush() {
			return
		}
	}
}

// INFLUXDB STARTUP RECOVERY
// ============================================================

const modelHistoryQuery = `
SELECT scooter_id, time, model_timestamp,
       "Motor_Temperature", "Battery_Temperature", "Motor_Vibration",
       "SoH", "Power_Consumption", "Load_Weight", "Motor_Torque",
       "Brake_Pad_Wear", data_source
FROM scooter_telemetry
WHERE model_timestamp IS NOT NULL
  AND "Motor_Temperature" IS NOT NULL
  AND "Battery_Temperature" IS NOT NULL
  AND "Motor_Vibration" IS NOT NULL
  AND "SoH" IS NOT NULL
  AND "Power_Consumption" IS NOT NULL
  AND "Load_Weight" IS NOT NULL
  AND "Motor_Torque" IS NOT NULL
  AND "Brake_Pad_Wear" IS NOT NULL
ORDER BY scooter_id, model_timestamp
`

func checkModelHistorySchema(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	database string,
	token string,
) (bool, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return false, fmt.Errorf("invalid InfluxDB URL: %w", err)
	}

	parsed.Path = "/api/v3/query_sql"

	params := parsed.Query()
	params.Set("db", database)
	params.Set("q", "SHOW COLUMNS FROM scooter_telemetry")
	params.Set("format", "jsonl")
	parsed.RawQuery = params.Encode()

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		parsed.String(),
		nil,
	)
	if err != nil {
		return false, fmt.Errorf("create model schema query: %w", err)
	}

	request.Header.Set("Accept", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	response, err := client.Do(request)
	if err != nil {
		return false, fmt.Errorf(
			"check model history schema: %w",
			withoutRequestURL(err),
		)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return false, fmt.Errorf(
			"check model history schema: InfluxDB returned %s",
			response.Status,
		)
	}

	type columnRow struct {
		ColumnName string `json:"column_name"`
	}

	required := []string{
		"model_timestamp",
		"Motor_Temperature",
		"Battery_Temperature",
		"Motor_Vibration",
		"SoH",
		"Power_Consumption",
		"Load_Weight",
		"Motor_Torque",
		"Brake_Pad_Wear",
		"data_source",
	}

	found := make(map[string]bool)
	decoder := json.NewDecoder(response.Body)

	for {
		var row columnRow
		if err := decoder.Decode(&row); err != nil {
			if err == io.EOF {
				break
			}
			return false, fmt.Errorf("decode model schema: %w", err)
		}
		found[row.ColumnName] = true
	}

	present := 0
	for _, column := range required {
		if found[column] {
			present++
		}
	}

	if present == 0 {
		return false, nil
	}

	if present != len(required) {
		return false, fmt.Errorf(
			"incomplete XModel schema: found %d of %d required columns",
			present,
			len(required),
		)
	}

	return true, nil
}

func loadModelHistory(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	database string,
	token string,
) ([]Telemetry, error) {
	hasSchema, err := checkModelHistorySchema(
		ctx,
		client,
		baseURL,
		database,
		token,
	)
	if err != nil {
		return nil, err
	}

	if !hasSchema {
		log.Printf(
			"XModel history recovery skipped: scooter_telemetry has no XModel columns yet",
		)
		return nil, nil
	}

	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid InfluxDB URL: %w", err)
	}

	parsed.Path = "/api/v3/query_sql"
	params := parsed.Query()
	params.Set("db", database)
	params.Set("q", modelHistoryQuery)
	params.Set("format", "jsonl")
	parsed.RawQuery = params.Encode()

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		parsed.String(),
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("create model history query: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("load model history: %w", withoutRequestURL(err))
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK ||
		response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("load model history: InfluxDB returned %s", response.Status)
	}

	type modelHistoryRow struct {
		ScooterID          string    `json:"scooter_id"`
		Timestamp          string    `json:"time"`
		ModelTimestamp     time.Time `json:"model_timestamp"`
		MotorTemperature   *float64  `json:"Motor_Temperature"`
		BatteryTemperature *float64  `json:"Battery_Temperature"`
		MotorVibration     *float64  `json:"Motor_Vibration"`
		SoH                *float64  `json:"SoH"`
		PowerConsumption   *float64  `json:"Power_Consumption"`
		LoadWeight         *float64  `json:"Load_Weight"`
		MotorTorque        *float64  `json:"Motor_Torque"`
		BrakePadWear       *float64  `json:"Brake_Pad_Wear"`
		DataSource         *string   `json:"data_source"`
	}

	var readings []Telemetry
	decoder := json.NewDecoder(response.Body)
	for {
		var row modelHistoryRow
		if err := decoder.Decode(&row); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("decode model history row: %w", err)
		}

		timestamp, err := time.Parse(time.RFC3339Nano, row.Timestamp)
		if err != nil {
			timestamp, err = time.ParseInLocation(
				"2006-01-02T15:04:05.999999999",
				row.Timestamp,
				time.UTC,
			)
		}
		if err != nil {
			return nil, fmt.Errorf(
				"invalid event timestamp for scooter %s: %w",
				row.ScooterID,
				err,
			)
		}

		readings = append(readings, Telemetry{
			ScooterID:          row.ScooterID,
			Timestamp:          timestamp,
			ModelTimestamp:     &row.ModelTimestamp,
			MotorTemperature:   row.MotorTemperature,
			BatteryTemperature: row.BatteryTemperature,
			MotorVibration:     row.MotorVibration,
			SoH:                row.SoH,
			PowerConsumption:   row.PowerConsumption,
			LoadWeight:         row.LoadWeight,
			MotorTorque:        row.MotorTorque,
			BrakePadWear:       row.BrakePadWear,
			DataSource:         row.DataSource,
		})
	}

	return readings, nil
}

func loadLatestTelemetry(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	database string,
	token string,
) ([]Telemetry, error) {

	query := `
        SELECT scooter_id, time, battery_temp_c, battery_voltage,
               motor_rpm, odometer_km, status
        FROM (
            SELECT *,
                   ROW_NUMBER() OVER (
                       PARTITION BY scooter_id
                       ORDER BY time DESC
                   ) AS row_num
            FROM scooter_telemetry
        )
        WHERE row_num = 1
        ORDER BY scooter_id
    `

	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid InfluxDB URL: %w", err)
	}

	parsed.Path = "/api/v3/query_sql"

	params := parsed.Query()
	params.Set("db", database)
	params.Set("q", query)
	params.Set("format", "jsonl")
	parsed.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		parsed.String(),
		nil,
	)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", "application/json")

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf(
			"InfluxDB recovery query failed: %w",
			withoutRequestURL(err),
		)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(
			"InfluxDB recovery query returned %s",
			resp.Status,
		)
	}

	type persistedRow struct {
		ScooterID      string  `json:"scooter_id"`
		Time           string  `json:"time"`
		BatteryTempC   float64 `json:"battery_temp_c"`
		BatteryVoltage float64 `json:"battery_voltage"`
		MotorRPM       float64 `json:"motor_rpm"`
		OdometerKM     float64 `json:"odometer_km"`
		Status         string  `json:"status"`
	}

	var telemetry []Telemetry
	decoder := json.NewDecoder(resp.Body)

	for {
		var row persistedRow

		if err := decoder.Decode(&row); err != nil {
			if err == io.EOF {
				break
			}

			return nil, fmt.Errorf(
				"failed to decode InfluxDB recovery result: %w",
				err,
			)
		}

		timestamp, err := time.Parse(
			time.RFC3339Nano,
			row.Time,
		)

		if err != nil {
			timestamp, err = time.ParseInLocation(
				"2006-01-02T15:04:05.999999999",
				row.Time,
				time.UTC,
			)
		}

		if err != nil {
			return nil, fmt.Errorf(
				"invalid timestamp for scooter %s: %w",
				row.ScooterID,
				err,
			)
		}

		telemetry = append(telemetry, Telemetry{
			ScooterID:      row.ScooterID,
			Timestamp:      timestamp,
			BatteryTempC:   row.BatteryTempC,
			BatteryVoltage: row.BatteryVoltage,
			MotorRPM:       row.MotorRPM,
			OdometerKM:     row.OdometerKM,
			Status:         row.Status,
		})
	}

	return telemetry, nil
}

// ============================================================
// 13. INFLUXDB ENDPOINT CONFIGURATION
// ============================================================

func influxWriteEndpoint(
	baseURL string,
	database string,
) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid INFLUXDB3_URL")
	}

	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf(
			"INFLUXDB3_URL must include a scheme and host",
		)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("INFLUXDB3_URL must use http or https")
	}
	if err := validateURLPort(parsed); err != nil {
		return "", fmt.Errorf("INFLUXDB3_URL has an invalid port")
	}
	if parsed.Fragment != "" {
		return "", fmt.Errorf("INFLUXDB3_URL must not contain a fragment")
	}
	if err := validateCredentialFreeURL(parsed); err != nil {
		return "", fmt.Errorf("INFLUXDB3_URL must not contain credentials")
	}

	parsed.Path = "/api/v3/write_lp"

	query := parsed.Query()
	query.Set("db", database)
	query.Set("precision", "nanosecond")

	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}

func newHTTPHandler(hub *Hub, auth serviceAuthConfig) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.Handle(
		"/api/scooters",
		withCORS(
			hub.allowedOrigins,
			auth.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", "GET, OPTIONS")
					writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}

				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(hub.Snapshot()); err != nil {
					log.Printf("encode scooter snapshot failed")
				}
			})),
		),
	)
	mux.HandleFunc("/ws", hub.ServeWS)

	return withRequestBodyLimit(1<<20, mux)
}

// ============================================================
// 14. APPLICATION ENTRY POINT
// ============================================================

func main() {
	_ = godotenv.Load("../../.env", "../.env", ".env")

	mode, err := runtimeModeFromEnv()
	if err != nil {
		log.Fatal(err)
	}

	mqttConfig, err := mqttClientConfigFromEnv(mode)
	if err != nil {
		log.Fatal(err)
	}
	mqttBroker := mqttConfig.Broker

	mqttTopic := getenv("MQTT_TOPIC", "evpulse/telemetry/+")

	httpAddr := getenv(
		"INGESTION_HTTP_ADDR",
		"127.0.0.1:8080",
	)

	influxToken, err := requiredInfluxToken(mode)
	if err != nil {
		log.Fatal(err)
	}
	authConfig, err := serviceAuthConfigFromEnv(mode)
	if err != nil {
		log.Fatal(err)
	}
	allowedOrigins, err := parseConfiguredOrigins(
		os.Getenv("INGESTION_ALLOWED_ORIGINS"),
		mode,
	)
	if err != nil {
		log.Fatal(err)
	}

	inferenceConfig, err := inferenceConfigFromEnv()
	if err != nil {
		log.Fatalf("invalid XModel inference configuration: %v", err)
	}

	thresholds := defaultHealthThresholds()

	thresholds.TempWarningC = getenvFloat(
		"TEMP_WARNING_C",
		thresholds.TempWarningC,
	)

	thresholds.TempCriticalC = getenvFloat(
		"TEMP_CRITICAL_C",
		thresholds.TempCriticalC,
	)

	thresholds.VoltageWarningV = getenvFloat(
		"VOLTAGE_WARNING_V",
		thresholds.VoltageWarningV,
	)

	thresholds.VoltageCriticalV = getenvFloat(
		"VOLTAGE_CRITICAL_V",
		thresholds.VoltageCriticalV,
	)

	if err := thresholds.validate(); err != nil {
		log.Fatalf("invalid health threshold configuration: %v", err)
	}

	maintenanceAlertConfig, err := maintenanceAlertConfigFromEnv()
	if err != nil {
		log.Fatalf("invalid XModel maintenance alert configuration: %v", err)
	}

	log.Printf(
		"health thresholds: temperature warning=%.1f°C critical=%.1f°C, voltage warning=%.1fV critical=%.1fV",
		thresholds.TempWarningC,
		thresholds.TempCriticalC,
		thresholds.VoltageWarningV,
		thresholds.VoltageCriticalV,
	)

	influxBaseURL := getenv(
		"INFLUXDB3_URL",
		"http://localhost:8181",
	)
	if err := validateInfluxTransport(influxBaseURL, mode); err != nil {
		log.Fatal(err)
	}

	influxDatabase := getenv(
		"INFLUXDB3_DATABASE",
		"telemetry",
	)
	log.Printf(
		"XModel maintenance alert thresholds: warning probability=%.3f recovery probability=%.3f",
		maintenanceAlertConfig.WarningProbabilityThreshold,
		maintenanceAlertConfig.RecoveryProbabilityThreshold,
	)

	hub := NewHub()
	modelHistory := NewModelHistoryManager()

	hub.allowedOrigins = allowedOrigins
	hub.auth = authConfig

	influxEndpoint, err := influxWriteEndpoint(
		influxBaseURL,
		influxDatabase,
	)
	if err != nil {
		log.Fatalf(
			"failed to build InfluxDB write endpoint: %v",
			err,
		)
	}

	influxHTTPClient := &http.Client{
		Timeout: 5 * time.Second,
	}
	// ---------------- STARTUP STATE RECOVERY ----------------

	recoveryCtx, cancelRecovery := context.WithTimeout(
		context.Background(),
		10*time.Second,
	)

	latestTelemetry, err := loadLatestTelemetry(
		recoveryCtx,
		influxHTTPClient,
		influxBaseURL,
		influxDatabase,
		influxToken,
	)

	if err != nil {
		cancelRecovery()
		log.Fatalf("vehicle state recovery failed: %v", err)
	}

	hub.Restore(latestTelemetry)

	log.Printf(
		"restored latest telemetry for %d scooters",
		len(latestTelemetry),
	)

	modelReadings, err := loadModelHistory(
		recoveryCtx,
		influxHTTPClient,
		influxBaseURL,
		influxDatabase,
		influxToken,
	)
	if err != nil {
		cancelRecovery()
		log.Fatalf("model history recovery failed: %v", err)
	}

	maintenanceAlertHistory, err := loadMaintenanceAlertHistory(
		recoveryCtx,
		influxHTTPClient,
		influxEndpoint,
		influxToken,
	)
	cancelRecovery()
	if err != nil {
		log.Fatalf("maintenance alert recovery failed: %v", err)
	}

	modelHistory.Restore(modelReadings)
	log.Printf("restored model history for %d readings", len(modelReadings))

	maintenanceAlertPersister := NewMaintenanceAlertPersister(
		NewInfluxMaintenanceAlertWriter(influxHTTPClient, influxEndpoint, influxToken),
	)
	maintenanceAlertEngine, err := NewMaintenanceAlertEngine(
		maintenanceAlertConfig,
		maintenanceAlertPersister,
		modelHistory,
	)
	if err != nil {
		log.Fatalf("initialize XModel maintenance alert engine: %v", err)
	}
	if err := maintenanceAlertEngine.Restore(maintenanceAlertHistory); err != nil {
		log.Fatalf("restore XModel maintenance alert state: %v", err)
	}
	log.Printf(
		"restored XModel maintenance alerts: transitions=%d vehicles=%d",
		len(maintenanceAlertHistory),
		maintenanceAlertEngine.VehicleCount(),
	)

	maintenanceAlertCtx, cancelMaintenanceAlerts := context.WithCancel(context.Background())
	defer cancelMaintenanceAlerts()

	predictionPersister := NewPredictionPersister(
		NewInfluxPredictionWriter(influxHTTPClient, influxEndpoint, influxToken),
	)
	inferenceScheduler, err := NewInferenceScheduler(
		inferenceConfig,
		modelHistory,
		func(result PredictionResult) {
			predictionWritten, alertWritten, slowPredictionClients, slowAlertClients, predictionErr, alertErr :=
				persistPredictionAndMaintenanceAlert(
					maintenanceAlertCtx,
					predictionPersister,
					maintenanceAlertEngine,
					hub,
					result,
				)
			if predictionErr != nil {
				metrics := predictionPersister.Metrics()
				log.Printf(
					"xmodel prediction persistence failed scooter_id=%s model_timestamp=%s failures=%d error=%v",
					result.ScooterID,
					result.ModelTimestamp.Format(time.RFC3339Nano),
					metrics.Failed,
					predictionErr,
				)
				return
			}
			if predictionWritten {
				log.Printf(
					"xmodel prediction persisted scooter_id=%s model_timestamp=%s inference_completed_at=%s",
					result.ScooterID,
					result.ModelTimestamp.Format(time.RFC3339Nano),
					result.InferenceCompletedAt.Format(time.RFC3339Nano),
				)
			} else {
				log.Printf(
					"xmodel prediction duplicate skipped scooter_id=%s model_timestamp=%s",
					result.ScooterID,
					result.ModelTimestamp.Format(time.RFC3339Nano),
				)
			}
			if slowPredictionClients > 0 {
				log.Printf(
					"xmodel prediction broadcast disconnected slow clients=%d scooter_id=%s",
					slowPredictionClients,
					result.ScooterID,
				)
			}
			if alertErr != nil {
				metrics := maintenanceAlertPersister.Metrics()
				log.Printf(
					"xmodel maintenance alert persistence failed vehicle_id=%s model_timestamp=%s failures=%d error=%v",
					result.VehicleID,
					result.ModelTimestamp.Format(time.RFC3339Nano),
					metrics.Failed,
					alertErr,
				)
				return
			}
			if alertWritten {
				log.Printf(
					"xmodel maintenance alert transition persisted vehicle_id=%s model_timestamp=%s",
					result.VehicleID,
					result.ModelTimestamp.Format(time.RFC3339Nano),
				)
			}
			if slowAlertClients > 0 {
				log.Printf(
					"xmodel maintenance alert broadcast disconnected slow clients=%d vehicle_id=%s",
					slowAlertClients,
					result.VehicleID,
				)
			}
		},
	)
	if err != nil {
		log.Fatalf("initialize XModel inference scheduler: %v", err)
	}
	if err := inferenceScheduler.Start(); err != nil {
		log.Fatalf("start XModel inference scheduler: %v", err)
	}
	if inferenceConfig.Enabled {
		log.Printf(
			"XModel inference enabled endpoint=%s workers=%d queue_capacity=%d",
			safeURLForLog(inferenceConfig.Endpoint),
			inferenceConfig.Workers,
			inferenceConfig.QueueCapacity,
		)
	} else {
		log.Printf("XModel inference disabled by configuration")
	}

	// ---------------- HTTP ROUTES ----------------

	// ---------------- HTTP SERVER ----------------

	server := &http.Server{
		Addr:              httpAddr,
		Handler:           newHTTPHandler(hub, authConfig),
		ReadTimeout:       15 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		WriteTimeout:      15 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	serverErr := make(chan error, 1)

	go func() {
		log.Printf("http listening on %s", httpAddr)

		err := server.ListenAndServe()

		if err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	// ---------------- MQTT MESSAGE HANDLER ----------------

	telemetryQueue := make(chan queuedTelemetry, telemetryQueueSize)
	workerCtx, workerCancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})

	go runBatchWriter(
		workerCtx,
		telemetryQueue,
		influxHTTPClient,
		influxEndpoint,
		influxToken,
		hub,
		workerDone,
	)

	intakeCtx, stopIntake := context.WithCancel(context.Background())

	// Prevent queue closure while a callback is still attempting to enqueue.
	var handlerMu sync.Mutex
	var handlerWG sync.WaitGroup
	acceptingMessages := true

	messageHandler := func(
		client mqtt.Client,
		msg mqtt.Message,
	) {
		handlerMu.Lock()
		if !acceptingMessages {
			handlerMu.Unlock()
			return
		}
		handlerWG.Add(1)
		handlerMu.Unlock()
		defer handlerWG.Done()

		t, err := parseTelemetry(msg.Payload(), thresholds)
		if err != nil {
			log.Printf("invalid telemetry on %s: %v", msg.Topic(), err)
			// Invalid payloads cannot be fixed by redelivery.
			msg.Ack()
			return
		}

		if !enqueueTelemetry(
			intakeCtx,
			telemetryQueue,
			modelHistory,
			inferenceScheduler,
			t,
			msg,
		) {
			// Leave unacknowledged for broker redelivery.
			return
		}
		// The batch worker owns persistence, broadcast, and ACK.
	}

	// ---------------- MQTT CLIENT ----------------

	subscriptionReady := make(chan error, 1)
	var firstSubscription sync.Once

	subscribe := func(c mqtt.Client) {
		token := c.Subscribe(mqttTopic, 1, messageHandler)
		if !token.WaitTimeout(10 * time.Second) {
			err := fmt.Errorf("MQTT subscription timed out for %s", mqttTopic)
			firstSubscription.Do(func() { subscriptionReady <- err })
			log.Printf("%v", err)
			return
		}

		if err := token.Error(); err != nil {
			firstSubscription.Do(func() { subscriptionReady <- err })
			log.Printf("MQTT subscription failed: %v", err)
			return
		}

		firstSubscription.Do(func() { subscriptionReady <- nil })
		log.Printf("subscribed to %s", mqttTopic)
	}

	options := mqtt.NewClientOptions().
		AddBroker(mqttBroker).
		SetClientID("evpulse-ingestion").
		SetCleanSession(false).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetAutoAckDisabled(true).
		SetOrderMatters(true).
		SetDefaultPublishHandler(messageHandler).
		SetOnConnectHandler(func(c mqtt.Client) {
			// Re-subscribe after every successful connection/reconnection.
			go subscribe(c)
		})
	if mqttConfig.Username != "" {
		options.SetUsername(mqttConfig.Username)
		options.SetPassword(mqttConfig.Password)
	}
	if mqttConfig.TLS != nil {
		options.SetTLSConfig(mqttConfig.TLS)
	}

	client := mqtt.NewClient(options)

	connectToken := client.Connect()
	if !connectToken.WaitTimeout(15 * time.Second) {
		log.Fatalf("MQTT connection timed out")
	}
	if err := connectToken.Error(); err != nil {
		log.Fatalf("MQTT connect failed: %v", err)
	}

	select {
	case err := <-subscriptionReady:
		if err != nil {
			log.Fatalf("initial MQTT subscription failed: %v", err)
		}
	case <-time.After(15 * time.Second):
		log.Fatalf("timed out waiting for initial MQTT subscription")
	}

	log.Printf("MQTT connected to %s", safeURLForLog(mqttBroker))

	// ---------------- GRACEFUL SHUTDOWN ----------------

	signalCtx, stopSignals := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stopSignals()

	select {
	case <-signalCtx.Done():
		log.Println("shutdown signal received")
	case err := <-serverErr:
		log.Printf("HTTP server failed: %v", err)
	}

	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		15*time.Second,
	)
	defer cancel()

	// Stop new callback work. The handler gate prevents WaitGroup Add/Wait races.
	handlerMu.Lock()
	acceptingMessages = false
	handlerMu.Unlock()
	stopIntake()
	cancelMaintenanceAlerts()
	if err := inferenceScheduler.Stop(shutdownCtx); err != nil {
		log.Printf("XModel inference shutdown: %v", err)
	}

	log.Println("disconnecting MQTT client")
	client.Disconnect(1000)

	// All callbacks have now either enqueued or returned without ACK.
	handlerWG.Wait()
	close(telemetryQueue)

	// Drain queued batches until the shutdown deadline.
	log.Println("draining telemetry queue")
	select {
	case <-workerDone:
		log.Println("telemetry queue drained")
	case <-shutdownCtx.Done():
		log.Printf(
			"telemetry drain deadline reached; cancelling worker; unacknowledged messages can be redelivered by the broker",
		)
		workerCancel()
		<-workerDone
	}
	workerCancel()

	// Stop accepting HTTP connections and drain active requests.
	log.Println("shutting down HTTP server")
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP graceful shutdown failed: %v", err)
		if closeErr := server.Close(); closeErr != nil {
			log.Printf("HTTP forced shutdown failed: %v", closeErr)
		}
	}

	// Close WebSocket clients and wait for their pumps.
	log.Println("shutting down WebSocket clients")
	if err := hub.Shutdown(shutdownCtx); err != nil {
		log.Printf("WebSocket shutdown did not complete cleanly: %v", err)
	}

	log.Println("ingestion service stopped")
}
