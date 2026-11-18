package main

import (
	"fmt"
	"github.com/gorilla/websocket"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestWSServer(t *testing.T, hub *Hub) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(hub.ServeWS))

	hub.allowedOrigins = parseAllowedOrigins(server.URL)

	t.Cleanup(server.Close)

	return server
}
func TestWithCORS(t *testing.T) {
	tests := []struct {
		name            string
		method          string
		origin          string
		wantStatus      int
		wantAllowOrigin string
		wantNextCalled  bool
	}{
		{
			name:            "allows configured origin",
			method:          http.MethodGet,
			origin:          "http://localhost:5173",
			wantStatus:      http.StatusOK,
			wantAllowOrigin: "http://localhost:5173",
			wantNextCalled:  true,
		},
		{
			name:            "answers preflight for configured origin",
			method:          http.MethodOptions,
			origin:          "http://localhost:5173",
			wantStatus:      http.StatusNoContent,
			wantAllowOrigin: "http://localhost:5173",
			wantNextCalled:  false,
		},
		{
			name:            "does not allow other origins",
			method:          http.MethodGet,
			origin:          "http://localhost:3000",
			wantStatus:      http.StatusOK,
			wantAllowOrigin: "",
			wantNextCalled:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nextCalled := false

			allowedOrigins := parseAllowedOrigins(
				"http://localhost:5173,http://localhost:4173",
			)

			handler := withCORS(
				allowedOrigins,
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					nextCalled = true
					w.WriteHeader(http.StatusOK)
				}),
			)

			req := httptest.NewRequest(tt.method, "/api/scooters", nil)
			req.Header.Set("Origin", tt.origin)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			if recorder.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}

			if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != tt.wantAllowOrigin {
				t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, tt.wantAllowOrigin)
			}

			if nextCalled != tt.wantNextCalled {
				t.Errorf("next handler called = %t, want %t", nextCalled, tt.wantNextCalled)
			}
		})
	}
}

func TestStatusFor(t *testing.T) {
	thresholds := defaultHealthThresholds()

	tests := []struct {
		name      string
		telemetry Telemetry
		want      string
	}{
		{
			name: "nominal values",
			telemetry: Telemetry{
				BatteryTempC:   35,
				BatteryVoltage: 52,
			},
			want: "nominal",
		},
		{
			name: "temperature just below warning",
			telemetry: Telemetry{
				BatteryTempC:   49.99,
				BatteryVoltage: 52,
			},
			want: "nominal",
		},
		{
			name: "temperature reaches warning threshold",
			telemetry: Telemetry{
				BatteryTempC:   50,
				BatteryVoltage: 52,
			},
			want: "warning",
		},
		{
			name: "temperature reaches urgent threshold",
			telemetry: Telemetry{
				BatteryTempC:   58,
				BatteryVoltage: 52,
			},
			want: "urgent",
		},
		{
			name: "voltage reaches warning threshold",
			telemetry: Telemetry{
				BatteryTempC:   35,
				BatteryVoltage: 47,
			},
			want: "warning",
		},
		{
			name: "voltage just above warning threshold",
			telemetry: Telemetry{
				BatteryTempC:   35,
				BatteryVoltage: 47.01,
			},
			want: "nominal",
		},
		{
			name: "voltage reaches urgent threshold",
			telemetry: Telemetry{
				BatteryTempC:   35,
				BatteryVoltage: 44,
			},
			want: "urgent",
		},
		{
			name: "urgent temperature takes precedence",
			telemetry: Telemetry{
				BatteryTempC:   58,
				BatteryVoltage: 47,
			},
			want: "urgent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := statusFor(tt.telemetry, thresholds)

			if got != tt.want {
				t.Errorf("statusFor() = %q, want %q", got, tt.want)
			}
		})
	}
}
func TestEscapeTag(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"plain value", "scooter01", "scooter01"},
		{"space", "scooter one", `scooter\ one`},
		{"comma", "scooter,one", `scooter\,one`},
		{"equals", "scooter=one", `scooter\=one`},
		{"backslash", `scooter\one`, `scooter\\one`},
		{"empty value", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := escapeTag(tt.input)

			if got != tt.want {
				t.Errorf("escapeTag(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestLineProtocol(t *testing.T) {
	timestamp := time.Unix(1, 2).UTC()

	tests := []struct {
		name      string
		telemetry Telemetry
		want      string
	}{
		{
			name: "formats telemetry correctly",
			telemetry: Telemetry{
				ScooterID:      "scooter01",
				Status:         "warning",
				BatteryTempC:   45.5,
				BatteryVoltage: 48.0,
				MotorRPM:       2500,
				OdometerKM:     1250.5,
				Timestamp:      timestamp,
			},
			want: "scooter_telemetry,scooter_id=scooter01,status=warning battery_temp_c=45.500000,battery_voltage=48.000000,motor_rpm=2500.000000,odometer_km=1250.500000 1000000002",
		},
		{
			name: "escapes special characters in tags",
			telemetry: Telemetry{
				ScooterID:      "scooter 1,zone=west",
				Status:         "warning",
				BatteryTempC:   40,
				BatteryVoltage: 50,
				MotorRPM:       1000,
				OdometerKM:     500,
				Timestamp:      timestamp,
			},
			want: "scooter_telemetry,scooter_id=scooter\\ 1\\,zone\\=west,status=warning battery_temp_c=40.000000,battery_voltage=50.000000,motor_rpm=1000.000000,odometer_km=500.000000 1000000002",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := lineProtocol(tt.telemetry)

			if got != tt.want {
				t.Errorf(
					"lineProtocol() mismatch\nGot:  %s\nWant: %s",
					got,
					tt.want,
				)
			}
		})
	}
}

func TestParseTelemetry(t *testing.T) {
	tests := []struct {
		name        string
		payload     string
		tempWarning float64
		wantStatus  string
		wantErr     bool
	}{
		{
			name: "parses valid nominal telemetry",
			payload: `{
				"scooter_id": "scooter01",
				"timestamp": "2026-11-09T10:00:00Z",
				"battery_temp_c": 35,
				"battery_voltage": 52,
				"motor_rpm": 2500,
				"odometer_km": 1250
			}`,
			tempWarning: 50,
			wantStatus:  "nominal",
		},
		{
			name: "calculates warning status",
			payload: `{
				"scooter_id": "scooter02",
				"timestamp": "2026-11-09T10:00:00Z",
				"battery_temp_c": 52,
				"battery_voltage": 52,
				"motor_rpm": 2000,
				"odometer_km": 500
			}`,
			tempWarning: 50,
			wantStatus:  "warning",
		},
		{
			name: "calculates urgent status",
			payload: `{
				"scooter_id": "scooter03",
				"timestamp": "2026-11-09T10:00:00Z",
				"battery_temp_c": 60,
				"battery_voltage": 52,
				"motor_rpm": 2000,
				"odometer_km": 500
			}`,
			tempWarning: 50,
			wantStatus:  "urgent",
		},
		{
			name:        "rejects malformed JSON",
			payload:     `{"scooter_id": "scooter01",`,
			tempWarning: 50,
			wantErr:     true,
		},
		{
			name: "incoming status is recalculated",
			payload: `{
				"scooter_id": "scooter04",
				"timestamp": "2026-11-09T10:00:00Z",
				"battery_temp_c": 35,
				"battery_voltage": 52,
				"motor_rpm": 2500,
				"odometer_km": 1250,
				"status": "urgent"
			}`,
			tempWarning: 50,
			wantStatus:  "nominal",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			thresholds := defaultHealthThresholds()
			thresholds.TempWarningC = tt.tempWarning
			thresholds.TempCriticalC = tt.tempWarning + 8

			got, err := parseTelemetry([]byte(tt.payload), thresholds)

			if (err != nil) != tt.wantErr {
				t.Fatalf("parseTelemetry() error = %v, wantErr %v", err, tt.wantErr)
			}

			if tt.wantErr {
				return
			}

			if got.Status != tt.wantStatus {
				t.Errorf("Status = %q, want %q", got.Status, tt.wantStatus)
			}

			if got.ScooterID == "" {
				t.Error("ScooterID should not be empty for this test payload")
			}
		})
	}
}

func TestValidateTelemetry(t *testing.T) {
	valid := Telemetry{
		ScooterID:      "SC-001",
		Timestamp:      time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC),
		BatteryTempC:   30,
		BatteryVoltage: 50,
		MotorRPM:       1000,
		OdometerKM:     100,
	}

	tests := []struct {
		name    string
		modify  func(*Telemetry)
		wantErr bool
	}{
		{"valid telemetry", func(t *Telemetry) {}, false},
		{"empty scooter ID", func(t *Telemetry) { t.ScooterID = "" }, true},
		{"whitespace scooter ID", func(t *Telemetry) { t.ScooterID = "   " }, true},
		{"zero timestamp", func(t *Telemetry) { t.Timestamp = time.Time{} }, true},
		{"temperature below minimum", func(t *Telemetry) { t.BatteryTempC = 21.99 }, true},
		{"voltage below minimum", func(t *Telemetry) { t.BatteryVoltage = 41.99 }, true},
		{"RPM below minimum", func(t *Telemetry) { t.MotorRPM = 249.99 }, true},
		{"negative odometer", func(t *Telemetry) { t.OdometerKM = -1 }, true},
		{"NaN temperature", func(t *Telemetry) { t.BatteryTempC = math.NaN() }, true},
		{"infinite voltage", func(t *Telemetry) { t.BatteryVoltage = math.Inf(1) }, true},
		{"negative infinite RPM", func(t *Telemetry) { t.MotorRPM = math.Inf(-1) }, true},
		{"NaN odometer", func(t *Telemetry) { t.OdometerKM = math.NaN() }, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			telemetry := valid
			tt.modify(&telemetry)

			err := validateTelemetry(telemetry)

			if (err != nil) != tt.wantErr {
				t.Errorf("validateTelemetry() error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}
func TestWritePoint(t *testing.T) {
	telemetry := Telemetry{
		ScooterID:      "SCOOTER-001",
		Timestamp:      time.Unix(100, 0).UTC(),
		BatteryTempC:   35.5,
		BatteryVoltage: 48.2,
		MotorRPM:       1200,
		OdometerKM:     150.5,
		Status:         "nominal",
	}

	tests := []struct {
		name        string
		statusCode  int
		token       string
		expectAuth  bool
		expectError bool
	}{
		{
			name:       "successful write",
			statusCode: http.StatusNoContent,
			token:      "test-token",
			expectAuth: true,
		},
		{
			name:       "successful write without token",
			statusCode: http.StatusOK,
		},
		{
			name:        "server rejects write",
			statusCode:  http.StatusBadRequest,
			token:       "test-token",
			expectAuth:  true,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost {
						t.Errorf("expected POST, got %s", r.Method)
					}

					if got := r.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
						t.Errorf("unexpected Content-Type: %s", got)
					}

					auth := r.Header.Get("Authorization")

					if tt.expectAuth && auth != "Bearer "+tt.token {
						t.Errorf("unexpected Authorization header: %s", auth)
					}

					if !tt.expectAuth && auth != "" {
						t.Errorf("expected no Authorization header, got %s", auth)
					}

					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("failed to read request body: %v", err)
					}

					if !strings.Contains(string(body), "scooter_telemetry") {
						t.Errorf("unexpected request body: %s", body)
					}

					w.WriteHeader(tt.statusCode)
				},
			))

			defer server.Close()

			client := server.Client()

			err := writePoint(client, server.URL, tt.token, telemetry)

			if tt.expectError && err == nil {
				t.Fatal("expected an error, got nil")
			}

			if !tt.expectError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
func TestWritePointNetworkFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))

	endpoint := server.URL
	server.Close()

	telemetry := Telemetry{
		ScooterID:      "SCOOTER-001",
		Timestamp:      time.Unix(100, 0).UTC(),
		BatteryTempC:   35.5,
		BatteryVoltage: 48.2,
		MotorRPM:       1200,
		OdometerKM:     150.5,
		Status:         "nominal",
	}

	client := &http.Client{
		Timeout: 2 * time.Second,
	}

	err := writePoint(client, endpoint, "", telemetry)

	if err == nil {
		t.Fatal("expected network error, got nil")
	}
}
func TestInfluxWriteEndpoint(t *testing.T) {
	tests := []struct {
		name      string
		baseURL   string
		database  string
		wantPath  string
		wantDB    string
		wantError bool
	}{
		{
			name:     "valid InfluxDB URL",
			baseURL:  "http://localhost:8181",
			database: "telemetry",
			wantPath: "/api/v3/write_lp",
			wantDB:   "telemetry",
		},
		{
			name:     "URL with existing path and query",
			baseURL:  "http://localhost:8181/old?org=test",
			database: "ev_data",
			wantPath: "/api/v3/write_lp",
			wantDB:   "ev_data",
		},
		{
			name:      "invalid URL",
			baseURL:   "://invalid-url",
			database:  "telemetry",
			wantError: true,
		},
		{
			name:      "missing scheme and host",
			baseURL:   "localhost:8181",
			database:  "telemetry",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := influxWriteEndpoint(tt.baseURL, tt.database)

			if tt.wantError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			parsed, err := url.Parse(got)
			if err != nil {
				t.Fatalf("generated invalid URL: %v", err)
			}

			if parsed.Path != tt.wantPath {
				t.Errorf("path = %q, want %q", parsed.Path, tt.wantPath)
			}

			query := parsed.Query()

			if query.Get("db") != tt.wantDB {
				t.Errorf("database = %q, want %q", query.Get("db"), tt.wantDB)
			}

			if query.Get("precision") != "nanosecond" {
				t.Errorf("precision = %q, want nanosecond", query.Get("precision"))
			}
		})
	}
}
func TestHubSnapshotAndBroadcast(t *testing.T) {
	hub := NewHub()

	if hub == nil {
		t.Fatal("expected NewHub to return a Hub")
	}

	if got := len(hub.Snapshot()); got != 0 {
		t.Fatalf("initial snapshot length = %d, want 0", got)
	}

	first := Telemetry{
		ScooterID:      "SCOOTER-001",
		Timestamp:      time.Unix(100, 0).UTC(),
		BatteryTempC:   35.5,
		BatteryVoltage: 48.2,
		MotorRPM:       1200,
		OdometerKM:     150.5,
		Status:         "nominal",
	}

	hub.Broadcast(first)

	snapshot := hub.Snapshot()

	if len(snapshot) != 1 {
		t.Fatalf("snapshot length = %d, want 1", len(snapshot))
	}

	if snapshot[0].ScooterID != first.ScooterID {
		t.Errorf("scooter ID = %q, want %q",
			snapshot[0].ScooterID, first.ScooterID)
	}

	// A newer reading for the same scooter should replace its state.
	updated := first
	updated.Timestamp = time.Unix(200, 0).UTC()
	updated.BatteryTempC = 40.5

	hub.Broadcast(updated)

	snapshot = hub.Snapshot()

	if len(snapshot) != 1 {
		t.Fatalf("snapshot length after update = %d, want 1",
			len(snapshot))
	}

	if snapshot[0].BatteryTempC != 40.5 {
		t.Errorf("temperature = %.2f, want 40.50",
			snapshot[0].BatteryTempC)
	}
}
func TestHubConcurrentAccess(t *testing.T) {
	hub := NewHub()

	const (
		writers = 10
		readers = 10
		updates = 100
	)

	var wg sync.WaitGroup

	for i := 0; i < writers; i++ {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for j := 0; j < updates; j++ {
				hub.Broadcast(Telemetry{
					ScooterID:      fmt.Sprintf("SCOOTER-%d", id),
					Timestamp:      time.Now().UTC(),
					BatteryTempC:   35.5,
					BatteryVoltage: 48.2,
					MotorRPM:       1200,
					OdometerKM:     float64(j),
					Status:         "nominal",
				})
			}
		}(i)
	}

	for i := 0; i < readers; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for j := 0; j < updates; j++ {
				_ = hub.Snapshot()
			}
		}()
	}

	wg.Wait()

	snapshot := hub.Snapshot()

	if len(snapshot) != writers {
		t.Fatalf("snapshot length = %d, want %d",
			len(snapshot), writers)
	}
}
func TestServeWSInitialSnapshot(t *testing.T) {
	hub := NewHub()

	expected := Telemetry{
		ScooterID:      "SCOOTER-001",
		Timestamp:      time.Unix(100, 0).UTC(),
		BatteryTempC:   35.5,
		BatteryVoltage: 48.2,
		MotorRPM:       1200,
		OdometerKM:     150.5,
		Status:         "nominal",
	}

	// Store telemetry before the WebSocket client connects.
	hub.Broadcast(expected)

	server := newTestWSServer(t, hub)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	header := http.Header{}
	header.Set("Origin", server.URL)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("WebSocket connection failed: %v", err)
	}
	defer conn.Close()

	// Prevent the test from hanging indefinitely.
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("failed to set read deadline: %v", err)
	}

	var received Telemetry

	if err := conn.ReadJSON(&received); err != nil {
		t.Fatalf("failed to receive initial snapshot: %v", err)
	}

	if received.ScooterID != expected.ScooterID {
		t.Errorf("scooter ID = %q, want %q",
			received.ScooterID, expected.ScooterID)
	}

	if received.BatteryTempC != expected.BatteryTempC {
		t.Errorf("temperature = %.2f, want %.2f",
			received.BatteryTempC, expected.BatteryTempC)
	}

	if received.Status != expected.Status {
		t.Errorf("status = %q, want %q",
			received.Status, expected.Status)
	}
}
func TestServeWSLiveBroadcast(t *testing.T) {
	hub := NewHub()

	server := newTestWSServer(t, hub)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	header := http.Header{}
	header.Set("Origin", server.URL)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("WebSocket connection failed: %v", err)
	}
	defer conn.Close()

	// Wait until ServeWS registers the connection.
	deadline := time.Now().Add(3 * time.Second)

	for {
		hub.mu.RLock()
		connected := len(hub.clients) == 1
		hub.mu.RUnlock()

		if connected {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("WebSocket client was not registered in Hub")
		}

		time.Sleep(5 * time.Millisecond)
	}

	expected := Telemetry{
		ScooterID:      "SCOOTER-002",
		Timestamp:      time.Now().UTC(),
		BatteryTempC:   38.5,
		BatteryVoltage: 47.8,
		MotorRPM:       1400,
		OdometerKM:     200.5,
		Status:         "nominal",
	}

	// Simulate new telemetry arriving from the MQTT handler.
	hub.Broadcast(expected)

	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("failed to set read deadline: %v", err)
	}

	var received Telemetry

	if err := conn.ReadJSON(&received); err != nil {
		t.Fatalf("failed to receive live broadcast: %v", err)
	}

	if received.ScooterID != expected.ScooterID {
		t.Errorf("scooter ID = %q, want %q",
			received.ScooterID, expected.ScooterID)
	}

	if received.BatteryTempC != expected.BatteryTempC {
		t.Errorf("temperature = %.2f, want %.2f",
			received.BatteryTempC, expected.BatteryTempC)
	}

	if received.BatteryVoltage != expected.BatteryVoltage {
		t.Errorf("voltage = %.2f, want %.2f",
			received.BatteryVoltage, expected.BatteryVoltage)
	}
}
func TestServeWSConcurrentSnapshotAndBroadcast(t *testing.T) {
	for iteration := 0; iteration < 100; iteration++ {
		hub := NewHub()

		// Ensure ServeWS has an existing snapshot to send.
		hub.Broadcast(Telemetry{
			ScooterID:      "SCOOTER-INITIAL",
			Timestamp:      time.Now().UTC(),
			BatteryTempC:   35.5,
			BatteryVoltage: 48.2,
			MotorRPM:       1200,
			OdometerKM:     100,
			Status:         "nominal",
		})

		server := newTestWSServer(t, hub)

		wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

		header := http.Header{}
		header.Set("Origin", server.URL)

		conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
		if err != nil {
			server.Close()
			t.Fatalf("iteration %d: WebSocket connection failed: %v",
				iteration, err)
		}

		var wg sync.WaitGroup
		wg.Add(1)

		go func() {
			defer wg.Done()

			for i := 0; i < 20; i++ {
				hub.Broadcast(Telemetry{
					ScooterID:      "SCOOTER-LIVE",
					Timestamp:      time.Now().UTC(),
					BatteryTempC:   38.5,
					BatteryVoltage: 47.8,
					MotorRPM:       1400,
					OdometerKM:     float64(i),
					Status:         "nominal",
				})
			}
		}()

		wg.Wait()

		_ = conn.Close()
		server.Close()
	}
}

func TestHubSlowClientDoesNotBlockOtherClients(t *testing.T) {
	hub := NewHub()

	slowClient := &Client{
		conn: nil, // No network writes are needed for this test.
		send: make(chan Telemetry, 1),
		done: make(chan struct{}),
	}

	healthyClient := &Client{
		conn: nil,
		send: make(chan Telemetry, 1),
		done: make(chan struct{}),
	}

	hub.mu.Lock()
	hub.clients[slowClient] = struct{}{}
	hub.clients[healthyClient] = struct{}{}
	hub.mu.Unlock()

	// Fill the slow client's queue.
	slowClient.send <- Telemetry{
		ScooterID: "SCOOTER-OLD",
	}

	// This broadcast should not block.
	hub.Broadcast(Telemetry{
		ScooterID: "SCOOTER-NEW",
	})

	// The slow client should have been removed.
	hub.mu.RLock()
	_, slowExists := hub.clients[slowClient]
	_, healthyExists := hub.clients[healthyClient]
	hub.mu.RUnlock()

	if slowExists {
		t.Fatal("slow client was not removed")
	}

	if !healthyExists {
		t.Fatal("healthy client was incorrectly removed")
	}

	// The healthy client should receive the new telemetry.
	select {
	case received := <-healthyClient.send:
		if received.ScooterID != "SCOOTER-NEW" {
			t.Fatalf(
				"expected SCOOTER-NEW, got %s",
				received.ScooterID,
			)
		}
	default:
		t.Fatal("healthy client did not receive telemetry")
	}

	// Verify the slow client's connection lifecycle was closed.
	select {
	case <-slowClient.done:
		// Expected.
	default:
		t.Fatal("slow client was not shut down")
	}
}

func TestServeWSRemovesDisconnectedClient(t *testing.T) {
	hub := NewHub()

	server := newTestWSServer(t, hub)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	header := http.Header{}
	header.Set("Origin", server.URL)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("WebSocket connection failed: %v", err)
	}

	// Wait until ServeWS registers the client.
	deadline := time.Now().Add(2 * time.Second)

	for {
		hub.mu.RLock()
		clientCount := len(hub.clients)
		hub.mu.RUnlock()

		if clientCount == 1 {
			break
		}

		if time.Now().After(deadline) {
			_ = conn.Close()
			t.Fatal("WebSocket client was not registered")
		}

		time.Sleep(10 * time.Millisecond)
	}

	// Simulate dashboard disconnection.
	if err := conn.Close(); err != nil {
		t.Fatalf("failed to close WebSocket connection: %v", err)
	}

	// Wait until readPump detects disconnection and removes
	// the client from the Hub.
	deadline = time.Now().Add(2 * time.Second)

	for {
		hub.mu.RLock()
		clientCount := len(hub.clients)
		hub.mu.RUnlock()

		if clientCount == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("disconnected client was not removed from Hub")
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func TestServeWSHeartbeat(t *testing.T) {
	tests := []struct {
		name             string
		respondToPing    bool
		expectDisconnect bool
	}{
		{
			name:             "responsive client remains connected",
			respondToPing:    true,
			expectDisconnect: false,
		},
		{
			name:             "unresponsive client is disconnected",
			respondToPing:    false,
			expectDisconnect: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := NewHub()

			// Use short heartbeat timings for testing.
			hub.pingInterval = 100 * time.Millisecond
			hub.pongWait = 350 * time.Millisecond

			server := newTestWSServer(t, hub)

			wsURL := "ws" + strings.TrimPrefix(
				server.URL,
				"http",
			)

			header := http.Header{}
			header.Set("Origin", server.URL)

			conn, _, err := websocket.DefaultDialer.Dial(
				wsURL,
				header,
			)
			if err != nil {
				t.Fatalf(
					"WebSocket connection failed: %v",
					err,
				)
			}
			defer conn.Close()

			// Wait until the client is registered.
			deadline := time.Now().Add(time.Second)

			for {
				hub.mu.RLock()
				clientCount := len(hub.clients)
				hub.mu.RUnlock()

				if clientCount == 1 {
					break
				}

				if time.Now().After(deadline) {
					t.Fatal("WebSocket client was not registered")
				}

				time.Sleep(10 * time.Millisecond)
			}

			if tt.respondToPing {
				// Client responds to every Ping with Pong.
				pingReceived := make(chan struct{}, 3)

				conn.SetPingHandler(func(appData string) error {
					err := conn.WriteControl(
						websocket.PongMessage,
						[]byte(appData),
						time.Now().Add(time.Second),
					)
					if err != nil {
						return err
					}

					select {
					case pingReceived <- struct{}{}:
					default:
					}

					return nil
				})

				// Reading is necessary for Gorilla WebSocket
				// to process Ping frames and invoke the handler.
				readDone := make(chan error, 1)

				go func() {
					for {
						_, _, err := conn.ReadMessage()
						if err != nil {
							readDone <- err
							return
						}
					}
				}()

				// Require three successful Ping/Pong exchanges.
				for i := 0; i < 3; i++ {
					select {
					case <-pingReceived:
						// Ping received and Pong sent.

					case err := <-readDone:
						t.Fatalf(
							"responsive client disconnected unexpectedly: %v",
							err,
						)

					case <-time.After(2 * time.Second):
						t.Fatal("expected heartbeat Ping was not received")
					}
				}

				// Verify that the client is still registered.
				hub.mu.RLock()
				clientCount := len(hub.clients)
				hub.mu.RUnlock()

				if clientCount != 1 {
					t.Fatalf(
						"expected 1 connected client, got %d",
						clientCount,
					)
				}

				// Close the client and wait for server cleanup.
				if err := conn.Close(); err != nil {
					t.Fatalf(
						"failed to close responsive client: %v",
						err,
					)
				}

				select {
				case <-readDone:
				case <-time.After(time.Second):
					t.Fatal("read pump did not stop after disconnect")
				}

			} else {
				// Client deliberately ignores Ping frames.
				conn.SetPingHandler(func(string) error {
					return nil
				})

				// Wait for the server's Pong timeout.
				deadline = time.Now().Add(2 * time.Second)

				for {
					hub.mu.RLock()
					clientCount := len(hub.clients)
					hub.mu.RUnlock()

					if clientCount == 0 {
						break
					}

					if time.Now().After(deadline) {
						t.Fatal(
							"unresponsive client was not removed from Hub",
						)
					}

					time.Sleep(10 * time.Millisecond)
				}
			}
		})
	}
}

func TestServeWSOriginValidation(t *testing.T) {
	tests := []struct {
		name           string
		origin         string
		expectAccepted bool
	}{
		{
			name:           "development origin accepted",
			origin:         "http://localhost:5173",
			expectAccepted: true,
		},
		{
			name:           "preview origin accepted",
			origin:         "http://localhost:4173",
			expectAccepted: true,
		},
		{
			name:           "unknown origin rejected",
			origin:         "http://malicious.example",
			expectAccepted: false,
		},
		{
			name:           "missing origin rejected",
			origin:         "",
			expectAccepted: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := NewHub()

			hub.allowedOrigins = parseAllowedOrigins(
				"http://localhost:5173,http://localhost:4173",
			)

			server := httptest.NewServer(
				http.HandlerFunc(hub.ServeWS),
			)
			defer server.Close()

			wsURL := "ws" + strings.TrimPrefix(
				server.URL,
				"http",
			)

			header := http.Header{}

			if tt.origin != "" {
				header.Set("Origin", tt.origin)
			}

			conn, response, err := websocket.DefaultDialer.Dial(
				wsURL,
				header,
			)

			if tt.expectAccepted {
				if err != nil {
					t.Fatalf(
						"expected origin %q to be accepted: %v",
						tt.origin,
						err,
					)
				}

				_ = conn.Close()
				return
			}

			if err == nil {
				_ = conn.Close()
				t.Fatalf(
					"expected origin %q to be rejected",
					tt.origin,
				)
			}

			if response == nil {
				t.Fatal("expected HTTP rejection response")
			}

			if response.StatusCode != http.StatusForbidden {
				t.Fatalf(
					"expected HTTP 403, got %d",
					response.StatusCode,
				)
			}
		})
	}
}

func TestHubRestoreMultipleScooters(t *testing.T) {
	hub := NewHub()

	now := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)

	items := []Telemetry{
		{
			ScooterID:      "SC-001",
			Timestamp:      now,
			BatteryTempC:   45,
			BatteryVoltage: 50,
			MotorRPM:       1200,
			OdometerKM:     100,
			Status:         "nominal",
		},
		{
			ScooterID:      "SC-002",
			Timestamp:      now.Add(time.Minute),
			BatteryTempC:   55,
			BatteryVoltage: 49,
			MotorRPM:       1500,
			OdometerKM:     200,
			Status:         "warning",
		},
	}

	hub.Restore(items)

	snapshot := hub.Snapshot()

	if len(snapshot) != 2 {
		t.Fatalf("snapshot length = %d, want 2", len(snapshot))
	}

	for _, expected := range items {
		found := false

		for _, actual := range snapshot {
			if actual.ScooterID == expected.ScooterID {
				found = true

				if !actual.Timestamp.Equal(expected.Timestamp) {
					t.Errorf("timestamp mismatch for %s", expected.ScooterID)
				}

				if actual.OdometerKM != expected.OdometerKM {
					t.Errorf("odometer mismatch for %s", expected.ScooterID)
				}
			}
		}

		if !found {
			t.Errorf("missing restored scooter %s", expected.ScooterID)
		}
	}
}

func TestHubRestoreDoesNotOverwriteNewerState(t *testing.T) {
	hub := NewHub()

	now := time.Now().UTC()

	newer := Telemetry{
		ScooterID:    "SC-001",
		Timestamp:    now,
		BatteryTempC: 45,
		OdometerKM:   150,
	}

	older := newer
	older.Timestamp = now.Add(-time.Hour)
	older.BatteryTempC = 35
	older.OdometerKM = 140

	hub.Broadcast(newer)
	hub.Restore([]Telemetry{older})

	snapshot := hub.Snapshot()

	if len(snapshot) != 1 {
		t.Fatalf("snapshot length = %d, want 1", len(snapshot))
	}

	if snapshot[0].BatteryTempC != 45 {
		t.Errorf("temperature = %.2f, want 45", snapshot[0].BatteryTempC)
	}

	if snapshot[0].OdometerKM != 150 {
		t.Errorf("odometer = %.2f, want 150", snapshot[0].OdometerKM)
	}
}

func TestHubBroadcastRejectsOlderAndDuplicateTelemetry(t *testing.T) {
	hub := NewHub()

	now := time.Now().UTC()

	original := Telemetry{
		ScooterID:    "SC-001",
		Timestamp:    now,
		BatteryTempC: 45,
		OdometerKM:   100,
	}

	hub.Broadcast(original)

	older := original
	older.Timestamp = now.Add(-time.Minute)
	older.BatteryTempC = 35

	duplicate := original
	duplicate.BatteryTempC = 40

	hub.Broadcast(older)
	hub.Broadcast(duplicate)

	snapshot := hub.Snapshot()

	if len(snapshot) != 1 {
		t.Fatalf("snapshot length = %d, want 1", len(snapshot))
	}

	if snapshot[0].BatteryTempC != 45 {
		t.Errorf(
			"temperature = %.2f, want 45",
			snapshot[0].BatteryTempC,
		)
	}

	if !snapshot[0].Timestamp.Equal(now) {
		t.Errorf("timestamp changed after stale telemetry")
	}
}
