package main

import (
	"context"
	"encoding/json"
	"fmt"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/gorilla/websocket"
	"github.com/joho/godotenv"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ============================================================
// 1. TELEMETRY MODEL
// ============================================================

type Telemetry struct {
	ScooterID      string    `json:"scooter_id"`
	Timestamp      time.Time `json:"timestamp"`
	BatteryTempC   float64   `json:"battery_temp_c"`
	BatteryVoltage float64   `json:"battery_voltage"`
	MotorRPM       float64   `json:"motor_rpm"`
	OdometerKM     float64   `json:"odometer_km"`
	Status         string    `json:"status"`
	DataState      string    `json:"data_state"`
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
	conn      *websocket.Conn
	send      chan Telemetry
	done      chan struct{}
	closeOnce sync.Once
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
		log.Printf("websocket upgrade failed: %v", err)
		return
	}

	client := &Client{
		conn: conn,
		send: make(chan Telemetry, clientSendBuffer),
		done: make(chan struct{}),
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

		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}

		if r.Method == http.MethodOptions {
			if !allowed {
				http.Error(w, "origin not allowed", http.StatusForbidden)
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
		return fmt.Errorf("execute InfluxDB batch request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK ||
		resp.StatusCode >= http.StatusMultipleChoices {
		details, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf(
			"InfluxDB batch write returned %s: %s",
			resp.Status,
			strings.TrimSpace(string(details)),
		)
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
		return nil, fmt.Errorf("InfluxDB recovery query failed: %w", err)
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
		return "", fmt.Errorf(
			"invalid INFLUXDB3_URL: %w",
			err,
		)
	}

	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf(
			"INFLUXDB3_URL must include a scheme and host",
		)
	}

	parsed.Path = "/api/v3/write_lp"

	query := parsed.Query()
	query.Set("db", database)
	query.Set("precision", "nanosecond")

	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}

// ============================================================
// 14. APPLICATION ENTRY POINT
// ============================================================

func main() {
	_ = godotenv.Load("../../.env", "../.env", ".env")

	mqttBroker := getenv(
		"MQTT_BROKER",
		"tcp://localhost:1883",
	)

	mqttTopic := getenv(
		"MQTT_TOPIC",
		"evpulse/telemetry/+",
	)

	httpAddr := getenv(
		"INGESTION_HTTP_ADDR",
		":8080",
	)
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

	influxToken := getenv(
		"INFLUXDB3_TOKEN",
		"evpulse-dev-token",
	)

	influxDatabase := getenv(
		"INFLUXDB3_DATABASE",
		"telemetry",
	)

	hub := NewHub()

	hub.allowedOrigins = parseAllowedOrigins(
		getenv("INGESTION_ALLOWED_ORIGINS", ""),
	)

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

	cancelRecovery()

	if err != nil {
		log.Fatalf("vehicle state recovery failed: %v", err)
	}

	hub.Restore(latestTelemetry)

	log.Printf(
		"restored latest telemetry for %d scooters",
		len(latestTelemetry),
	)
	// ---------------- HTTP ROUTES ----------------

	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.Handle(
		"/api/scooters",
		withCORS(
			hub.allowedOrigins,
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", "GET, OPTIONS")
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}

				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(hub.Snapshot()); err != nil {
					log.Printf("encode scooter snapshot: %v", err)
				}
			}),
		),
	)

	mux.HandleFunc("/ws", hub.ServeWS)

	// ---------------- HTTP SERVER ----------------

	server := &http.Server{
		Addr:              httpAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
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

		select {
		case telemetryQueue <- queuedTelemetry{
			telemetry:  t,
			message:    msg,
			enqueuedAt: time.Now(),
		}:
			// The batch worker owns persistence, broadcast, and ACK.
		case <-intakeCtx.Done():
			// Leave unacknowledged for broker redelivery.
			return
		}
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

	log.Printf("MQTT connected to %s", mqttBroker)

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
