package main

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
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
			wantStatus:      http.StatusForbidden,
			wantAllowOrigin: "",
			wantNextCalled:  false,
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
			if got := recorder.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("Access-Control-Allow-Credentials = %q, want empty", got)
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

func float64Pointer(value float64) *float64 {
	return &value
}

func timePointer(value time.Time) *time.Time {
	return &value
}

func stringPointer(value string) *string {
	return &value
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
		{
			name: "includes XModel fields and preserves actual event time",
			telemetry: Telemetry{
				ScooterID:          "scooter01",
				Status:             "nominal",
				BatteryTempC:       35,
				BatteryVoltage:     50,
				MotorRPM:           1000,
				OdometerKM:         500,
				MotorTemperature:   float64Pointer(40.5),
				BatteryTemperature: float64Pointer(35),
				MotorVibration:     float64Pointer(0.25),
				SoH:                float64Pointer(0.9),
				PowerConsumption:   float64Pointer(100.25),
				LoadWeight:         float64Pointer(1000),
				MotorTorque:        float64Pointer(200.5),
				BrakePadWear:       float64Pointer(0.75),
				ModelTimestamp:     timePointer(time.Date(2040, 1, 2, 3, 4, 5, 123456789, time.UTC)),
				DataSource:         stringPointer(`sim "fleet"\route`),
				Timestamp:          timestamp,
			},
			want: `scooter_telemetry,scooter_id=scooter01,status=nominal battery_temp_c=35.000000,battery_voltage=50.000000,motor_rpm=1000.000000,odometer_km=500.000000,Motor_Temperature=40.5,Battery_Temperature=35,Motor_Vibration=0.25,SoH=0.9,Power_Consumption=100.25,Load_Weight=1000,Motor_Torque=200.5,Brake_Pad_Wear=0.75,model_timestamp="2040-01-02T03:04:05.123456789Z",data_source="sim \"fleet\"\\route" 1000000002`,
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

func TestLineProtocolOmitsAbsentXModelFields(t *testing.T) {
	telemetry := Telemetry{
		ScooterID:      "scooter01",
		Status:         "nominal",
		BatteryTempC:   35,
		BatteryVoltage: 50,
		MotorRPM:       1000,
		OdometerKM:     500,
		Timestamp:      time.Unix(1, 2).UTC(),
	}

	line := lineProtocol(telemetry)
	for _, field := range []string{
		"Motor_Temperature=",
		"Battery_Temperature=",
		"Motor_Vibration=",
		"SoH=",
		"Power_Consumption=",
		"Load_Weight=",
		"Motor_Torque=",
		"Brake_Pad_Wear=",
		"model_timestamp=",
		"data_source=",
	} {
		if strings.Contains(line, field) {
			t.Errorf("lineProtocol() unexpectedly contains %q: %s", field, line)
		}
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

func TestParseTelemetryLeavesXModelFieldsNilWhenAbsent(t *testing.T) {
	payload := []byte(`{
		"scooter_id": "SC-001",
		"timestamp": "2026-11-09T10:00:00Z",
		"battery_temp_c": 30,
		"battery_voltage": 50,
		"motor_rpm": 1000,
		"odometer_km": 100
	}`)

	telemetry, err := parseTelemetry(payload, defaultHealthThresholds())
	if err != nil {
		t.Fatalf("parseTelemetry() error = %v", err)
	}

	if telemetry.MotorTemperature != nil ||
		telemetry.BatteryTemperature != nil ||
		telemetry.MotorVibration != nil ||
		telemetry.SoH != nil ||
		telemetry.PowerConsumption != nil ||
		telemetry.LoadWeight != nil ||
		telemetry.MotorTorque != nil ||
		telemetry.BrakePadWear != nil ||
		telemetry.ModelTimestamp != nil ||
		telemetry.DataSource != nil {
		t.Fatalf("optional XModel fields should remain nil: %+v", telemetry)
	}
}

func TestParseTelemetryCompleteXModelMessage(t *testing.T) {
	payload := []byte(`{
		"scooter_id": "SC-001",
		"timestamp": "2026-11-09T10:00:00Z",
		"battery_temp_c": 30,
		"battery_voltage": 50,
		"motor_rpm": 1000,
		"odometer_km": 100,
		"Motor_Temperature": 40.5,
		"Battery_Temperature": 35.25,
		"Motor_Vibration": 0.25,
		"SoH": 0.9,
		"Power_Consumption": 100.25,
		"Load_Weight": 1000,
		"Motor_Torque": 200.5,
		"Brake_Pad_Wear": 0.75,
		"model_timestamp": "2040-01-02T03:04:05.123456789Z",
		"data_source": "simulated"
	}`)

	telemetry, err := parseTelemetry(payload, defaultHealthThresholds())
	if err != nil {
		t.Fatalf("parseTelemetry() error = %v", err)
	}

	measurements := []struct {
		name  string
		value *float64
		want  float64
	}{
		{"Motor_Temperature", telemetry.MotorTemperature, 40.5},
		{"Battery_Temperature", telemetry.BatteryTemperature, 35.25},
		{"Motor_Vibration", telemetry.MotorVibration, 0.25},
		{"SoH", telemetry.SoH, 0.9},
		{"Power_Consumption", telemetry.PowerConsumption, 100.25},
		{"Load_Weight", telemetry.LoadWeight, 1000},
		{"Motor_Torque", telemetry.MotorTorque, 200.5},
		{"Brake_Pad_Wear", telemetry.BrakePadWear, 0.75},
	}
	for _, measurement := range measurements {
		if measurement.value == nil || *measurement.value != measurement.want {
			t.Errorf("%s = %v, want %v", measurement.name, measurement.value, measurement.want)
		}
	}

	wantModelTimestamp := time.Date(2040, 1, 2, 3, 4, 5, 123456789, time.UTC)
	if telemetry.ModelTimestamp == nil ||
		!telemetry.ModelTimestamp.Equal(wantModelTimestamp) {
		t.Errorf("model_timestamp = %v, want %v", telemetry.ModelTimestamp, wantModelTimestamp)
	}
	if telemetry.DataSource == nil || *telemetry.DataSource != "simulated" {
		t.Errorf("data_source = %v, want simulated", telemetry.DataSource)
	}
}

func TestValidateTelemetry(t *testing.T) {
	valid := validTelemetry()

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

func TestValidateXModelMeasurements(t *testing.T) {
	tests := []struct {
		name string
		min  float64
		max  float64
		set  func(*Telemetry, *float64)
	}{
		{"Motor_Temperature", 33.86, 82.30, func(t *Telemetry, v *float64) { t.MotorTemperature = v }},
		{"Battery_Temperature", 26.70, 48.99, func(t *Telemetry, v *float64) { t.BatteryTemperature = v }},
		{"Motor_Vibration", 0.00, 1.7999, func(t *Telemetry, v *float64) { t.MotorVibration = v }},
		{"SoH", 0.6806, 1.00, func(t *Telemetry, v *float64) { t.SoH = v }},
		{"Power_Consumption", 63.65, 241.92, func(t *Telemetry, v *float64) { t.PowerConsumption = v }},
		{"Load_Weight", 500, 1499, func(t *Telemetry, v *float64) { t.LoadWeight = v }},
		{"Motor_Torque", 77.19, 334.98, func(t *Telemetry, v *float64) { t.MotorTorque = v }},
		{"Brake_Pad_Wear", 0.5213, 0.9776, func(t *Telemetry, v *float64) { t.BrakePadWear = v }},
	}

	for _, measurement := range tests {
		t.Run(measurement.name, func(t *testing.T) {
			for _, value := range []float64{measurement.min, measurement.max} {
				telemetry := validTelemetry()
				measurement.set(&telemetry, float64Pointer(value))
				if err := validateTelemetry(telemetry); err != nil {
					t.Errorf("validateTelemetry(%s=%v) error = %v", measurement.name, value, err)
				}
			}

			invalidValues := []struct {
				name  string
				value float64
			}{
				{"below minimum", measurement.min - 0.01},
				{"above maximum", measurement.max + 0.01},
				{"NaN", math.NaN()},
				{"positive infinity", math.Inf(1)},
				{"negative infinity", math.Inf(-1)},
			}
			for _, invalid := range invalidValues {
				t.Run(invalid.name, func(t *testing.T) {
					telemetry := validTelemetry()
					measurement.set(&telemetry, float64Pointer(invalid.value))
					if err := validateTelemetry(telemetry); err == nil {
						t.Errorf("validateTelemetry(%s=%v) expected an error", measurement.name, invalid.value)
					}
				})
			}
		})
	}
}

func TestValidateModelTimestamp(t *testing.T) {
	tests := []struct {
		name      string
		timestamp *time.Time
		wantErr   bool
	}{
		{"omitted", nil, false},
		{"valid future virtual timestamp", timePointer(time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)), false},
		{"zero timestamp", timePointer(time.Time{}), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			telemetry := validTelemetry()
			telemetry.ModelTimestamp = tt.timestamp
			if err := validateTelemetry(telemetry); (err != nil) != tt.wantErr {
				t.Errorf("validateTelemetry() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func validTelemetry() Telemetry {
	return Telemetry{
		ScooterID:      "SC-001",
		Timestamp:      time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC),
		BatteryTempC:   30,
		BatteryVoltage: 50,
		MotorRPM:       1000,
		OdometerKM:     100,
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
		ScooterID:          "SCOOTER-002",
		Timestamp:          time.Now().UTC(),
		BatteryTempC:       38.5,
		BatteryVoltage:     47.8,
		MotorRPM:           1400,
		OdometerKM:         200.5,
		MotorTemperature:   float64Pointer(42),
		BatteryTemperature: float64Pointer(34),
		MotorVibration:     float64Pointer(0.3),
		SoH:                float64Pointer(0.9),
		PowerConsumption:   float64Pointer(100),
		LoadWeight:         float64Pointer(1000),
		MotorTorque:        float64Pointer(200),
		BrakePadWear:       float64Pointer(0.8),
		ModelTimestamp:     timePointer(time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)),
		DataSource:         stringPointer("simulated"),
		Status:             "nominal",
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

	xmodelFields := []struct {
		name string
		got  *float64
		want *float64
	}{
		{"Motor_Temperature", received.MotorTemperature, expected.MotorTemperature},
		{"Battery_Temperature", received.BatteryTemperature, expected.BatteryTemperature},
		{"Motor_Vibration", received.MotorVibration, expected.MotorVibration},
		{"SoH", received.SoH, expected.SoH},
		{"Power_Consumption", received.PowerConsumption, expected.PowerConsumption},
		{"Load_Weight", received.LoadWeight, expected.LoadWeight},
		{"Motor_Torque", received.MotorTorque, expected.MotorTorque},
		{"Brake_Pad_Wear", received.BrakePadWear, expected.BrakePadWear},
	}
	for _, field := range xmodelFields {
		if field.got == nil || *field.got != *field.want {
			t.Errorf("%s = %v, want %v", field.name, field.got, *field.want)
		}
	}
	if received.ModelTimestamp == nil ||
		!received.ModelTimestamp.Equal(*expected.ModelTimestamp) {
		t.Errorf("model_timestamp = %v, want %v", received.ModelTimestamp, expected.ModelTimestamp)
	}
	if received.DataSource == nil || *received.DataSource != *expected.DataSource {
		t.Errorf("data_source = %v, want %v", received.DataSource, expected.DataSource)
	}
}

func TestServeWSPredictionEvent(t *testing.T) {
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

	result := validPredictionResult()
	event := newPredictionEvent(result)
	if disconnected := hub.BroadcastPrediction(event); disconnected != 0 {
		t.Fatalf("disconnected clients = %d, want 0", disconnected)
	}

	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("failed to set read deadline: %v", err)
	}
	var received PredictionEvent
	if err := conn.ReadJSON(&received); err != nil {
		t.Fatalf("failed to receive prediction event: %v", err)
	}
	if received.EventType != "xmodel.prediction" ||
		received.SchemaVersion != 1 ||
		received.VehicleID != result.VehicleID ||
		received.RULPredictedHours != result.RULPredictedHours ||
		received.RULConservativeHours != result.RULConservativeHours ||
		received.FailureProbability != result.FailureProbability ||
		received.IsCritical != result.IsCritical ||
		received.ThresholdsUsed != result.ThresholdsUsed ||
		!received.ModelTimestamp.Equal(result.ModelTimestamp) ||
		!received.InferenceCompletedAt.Equal(result.InferenceCompletedAt) {
		t.Fatalf("WebSocket prediction event does not match expected payload: %+v", received)
	}
	if received.ModelTimestamp.Equal(received.InferenceCompletedAt) {
		t.Fatal("model and operational timestamps should remain distinct")
	}
	if got := len(hub.Snapshot()); got != 0 {
		t.Fatalf("prediction event changed telemetry snapshot; got %d items", got)
	}
}

func TestHubConcurrentPredictionBroadcasts(t *testing.T) {
	const broadcastCount = 128
	hub := NewHub()
	client := &Client{
		send:           make(chan Telemetry, broadcastCount),
		predictionSend: make(chan PredictionEvent, broadcastCount),
		done:           make(chan struct{}),
	}
	hub.mu.Lock()
	hub.clients[client] = struct{}{}
	hub.mu.Unlock()

	start := make(chan struct{})
	var wait sync.WaitGroup
	for i := 0; i < broadcastCount; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			hub.BroadcastPrediction(PredictionEvent{
				EventType:     PredictionEventType,
				SchemaVersion: PredictionEventSchemaVersion,
			})
		}()
	}
	close(start)
	wait.Wait()

	if got := len(client.predictionSend); got != broadcastCount {
		t.Fatalf("queued prediction events = %d, want %d", got, broadcastCount)
	}
	hub.mu.RLock()
	_, stillConnected := hub.clients[client]
	hub.mu.RUnlock()
	if !stillConnected {
		t.Fatal("client was removed despite having sufficient queue capacity")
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

func modelHistoryReading(
	scooterID string,
	modelTimestamp time.Time,
	eventTimestamp time.Time,
) Telemetry {
	motorTemperature := 40.0
	batteryTemperature := 35.0
	motorVibration := 0.2
	soh := 0.9
	powerConsumption := 100.0
	loadWeight := 1000.0
	motorTorque := 150.0
	brakePadWear := 0.8

	return Telemetry{
		ScooterID:          scooterID,
		Timestamp:          eventTimestamp,
		MotorTemperature:   &motorTemperature,
		BatteryTemperature: &batteryTemperature,
		MotorVibration:     &motorVibration,
		SoH:                &soh,
		PowerConsumption:   &powerConsumption,
		LoadWeight:         &loadWeight,
		MotorTorque:        &motorTorque,
		BrakePadWear:       &brakePadWear,
		ModelTimestamp:     &modelTimestamp,
	}
}

func TestModelHistoryManagerMaintainsIndependentScooters(t *testing.T) {
	history := NewModelHistoryManager()
	modelTimestamp := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)

	if !history.Add(modelHistoryReading("SC-001", modelTimestamp, modelTimestamp)) {
		t.Fatal("expected first scooter reading to be accepted")
	}
	if !history.Add(modelHistoryReading("SC-002", modelTimestamp, modelTimestamp)) {
		t.Fatal("expected second scooter reading to be accepted")
	}

	if got := len(history.Readings("SC-001")); got != 1 {
		t.Errorf("SC-001 history length = %d, want 1", got)
	}
	if got := len(history.Readings("SC-002")); got != 1 {
		t.Errorf("SC-002 history length = %d, want 1", got)
	}
}

func TestModelHistoryManagerDeduplicatesByModelTimestamp(t *testing.T) {
	history := NewModelHistoryManager()
	modelTimestamp := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	first := modelHistoryReading("SC-001", modelTimestamp, modelTimestamp)
	duplicate := modelHistoryReading(
		"SC-001",
		modelTimestamp,
		modelTimestamp.Add(time.Hour),
	)

	if !history.Add(first) {
		t.Fatal("expected first reading to be accepted")
	}
	if history.Add(duplicate) {
		t.Fatal("expected duplicate model timestamp to be ignored")
	}
	if got := len(history.Readings("SC-001")); got != 1 {
		t.Fatalf("history length = %d, want 1", got)
	}
}

func TestModelHistoryManagerOrdersByModelTimestamp(t *testing.T) {
	history := NewModelHistoryManager()
	start := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	laterModel := modelHistoryReading(
		"SC-001",
		start.Add(time.Hour),
		start,
	)
	earlierModel := modelHistoryReading(
		"SC-001",
		start,
		start.Add(2*time.Hour),
	)

	history.Restore([]Telemetry{laterModel, earlierModel})
	readings := history.Readings("SC-001")

	if len(readings) != 2 {
		t.Fatalf("history length = %d, want 2", len(readings))
	}
	if !readings[0].ModelTimestamp.Equal(start) ||
		!readings[1].ModelTimestamp.Equal(start.Add(time.Hour)) {
		t.Fatalf("history not ordered by model timestamp: %+v", readings)
	}
	if !readings[0].Timestamp.Equal(start.Add(2 * time.Hour)) {
		t.Errorf("actual timestamp was not preserved independently")
	}
}

func TestModelHistoryManagerRejectsOlderReadingBeforeRetentionLimit(t *testing.T) {
	history := NewModelHistoryManager()
	anchor := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)

	for i := 0; i < 10; i++ {
		timestamp := anchor.Add(time.Duration(i) * 15 * time.Minute)
		if !history.Add(modelHistoryReading("SC-001", timestamp, timestamp)) {
			t.Fatalf("expected reading %d to be accepted during initial construction", i)
		}
	}

	older := modelHistoryReading(
		"SC-001",
		anchor.Add(-15*time.Minute),
		anchor.Add(-15*time.Minute),
	)
	if history.Add(older) {
		t.Fatal("reading older than the established lifecycle anchor was accepted")
	}

	readings := history.Readings("SC-001")
	if len(readings) != 10 {
		t.Fatalf("history length = %d, want 10", len(readings))
	}
	if !readings[0].ModelTimestamp.Equal(anchor) {
		t.Errorf("lifecycle anchor = %s, want %s", readings[0].ModelTimestamp, anchor)
	}
}

func TestModelHistoryManagerExcludesLegacyAndIncompleteReadings(t *testing.T) {
	history := NewModelHistoryManager()
	now := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	legacy := Telemetry{ScooterID: "SC-001", Timestamp: now}
	incomplete := modelHistoryReading("SC-001", now, now)
	incomplete.MotorTorque = nil

	if history.Add(legacy) {
		t.Fatal("legacy reading without model data was accepted")
	}
	if history.Add(incomplete) {
		t.Fatal("incomplete model reading was accepted")
	}
	if got := len(history.Readings("SC-001")); got != 0 {
		t.Fatalf("history length = %d, want 0", got)
	}
}

func TestModelHistoryManagerRetainsLifecycleAnchor(t *testing.T) {
	history := NewModelHistoryManager()
	start := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)

	history.Add(modelHistoryReading("SC-001", start, start.Add(400*time.Hour)))
	for i := 400; i >= 1; i-- {
		modelTimestamp := start.Add(time.Duration(i) * time.Minute)
		eventTimestamp := start.Add(time.Duration(400-i) * time.Hour)
		history.Add(modelHistoryReading("SC-001", modelTimestamp, eventTimestamp))
	}

	readings := history.Readings("SC-001")
	if len(readings) != modelHistoryLimit {
		t.Fatalf("history length = %d, want %d", len(readings), modelHistoryLimit)
	}
	if !readings[0].ModelTimestamp.Equal(start) {
		t.Errorf("lifecycle anchor = %s, want %s", readings[0].ModelTimestamp, start)
	}
	if !readings[1].ModelTimestamp.Equal(start.Add(2 * time.Minute)) {
		t.Errorf("second retained timestamp = %s, want lifecycle minute 2", readings[1].ModelTimestamp)
	}
	if !readings[len(readings)-1].ModelTimestamp.Equal(start.Add(400 * time.Minute)) {
		t.Errorf("latest timestamp = %s, want lifecycle minute 400", readings[len(readings)-1].ModelTimestamp)
	}

	olderThanAnchor := modelHistoryReading(
		"SC-001",
		start.Add(-time.Minute),
		start.Add(-time.Hour),
	)
	if history.Add(olderThanAnchor) {
		t.Fatal("reading older than the lifecycle anchor was accepted")
	}
	readings = history.Readings("SC-001")
	if len(readings) != modelHistoryLimit ||
		!readings[0].ModelTimestamp.Equal(start) {
		t.Fatalf("older reading replaced lifecycle anchor: %+v", readings)
	}
}

func TestLoadModelHistoryRestoresUsableManagerHistory(t *testing.T) {
	start := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	firstEvent := start.Add(3 * time.Hour)
	secondEvent := start.Add(2 * time.Hour)
	firstModel := start
	secondModel := start.Add(15 * time.Minute)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/query_sql" {
			t.Errorf("request path = %q, want /api/v3/query_sql", r.URL.Path)
		}
		if r.URL.Query().Get("db") != "evpulse" {
			t.Errorf("database = %q, want evpulse", r.URL.Query().Get("db"))
		}
		if r.URL.Query().Get("format") != "jsonl" {
			t.Errorf("format = %q, want jsonl", r.URL.Query().Get("format"))
		}
		query := r.URL.Query().Get("q")

		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("missing configured InfluxDB authorization")
		}

		if strings.HasPrefix(strings.TrimSpace(query), "SHOW COLUMNS") {
			columns := []string{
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

			for _, column := range columns {
				_, _ = fmt.Fprintf(
					w,
					`{"column_name":%q}`+"\n",
					column,
				)
			}
			return
		}

		for _, required := range []string{
			"SELECT scooter_id, time, model_timestamp",
			`"Motor_Temperature"`,
			`"Battery_Temperature"`,
			`"Motor_Vibration"`,
			`"SoH"`,
			`"Power_Consumption"`,
			`"Load_Weight"`,
			`"Motor_Torque"`,
			`"Brake_Pad_Wear"`,
			"data_source",
			"FROM scooter_telemetry",
		} {
			if !strings.Contains(query, required) {
				t.Errorf("SQL query missing %q: %s", required, query)
			}
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("missing configured InfluxDB authorization")
		}

		_, _ = fmt.Fprintf(w,
			`{"scooter_id":"SC-001","time":%q,"model_timestamp":%q,"Motor_Temperature":40,"Battery_Temperature":35,"Motor_Vibration":0.2,"SoH":0.9,"Power_Consumption":100,"Load_Weight":1000,"Motor_Torque":150,"Brake_Pad_Wear":0.8,"data_source":"simulated"}`+"\n"+
				`{"scooter_id":"SC-001","time":%q,"model_timestamp":%q,"Motor_Temperature":41,"Battery_Temperature":36,"Motor_Vibration":0.3,"SoH":0.89,"Power_Consumption":110,"Load_Weight":1100,"Motor_Torque":160,"Brake_Pad_Wear":0.79,"data_source":"simulated"}`+"\n",
			firstEvent.Format(time.RFC3339Nano),
			firstModel.Format(time.RFC3339Nano),
			secondEvent.Format(time.RFC3339Nano),
			secondModel.Format(time.RFC3339Nano),
		)
	}))
	defer server.Close()

	readings, err := loadModelHistory(
		context.Background(),
		server.Client(),
		server.URL,
		"evpulse",
		"test-token",
	)
	if err != nil {
		t.Fatalf("loadModelHistory returned error: %v", err)
	}

	history := NewModelHistoryManager()
	history.Restore(readings)
	restored := history.Readings("SC-001")
	if len(restored) != 2 {
		t.Fatalf("restored history length = %d, want 2", len(restored))
	}
	if !restored[0].ModelTimestamp.Equal(firstModel) ||
		!restored[1].ModelTimestamp.Equal(secondModel) {
		t.Fatalf("restored readings not ordered by model time: %+v", restored)
	}
	if !restored[0].Timestamp.Equal(firstEvent) ||
		!restored[1].Timestamp.Equal(secondEvent) {
		t.Fatalf("restored actual timestamps were changed")
	}
	if restored[0].MotorTemperature == nil ||
		*restored[0].MotorTemperature != 40 {
		t.Fatal("restored model measurement is missing")
	}
	if restored[0].DataSource == nil || *restored[0].DataSource != "simulated" {
		t.Fatal("restored data_source is missing")
	}
}

func TestLoadModelHistorySkipsLegacySchema(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(
			strings.TrimSpace(r.URL.Query().Get("q")),
			"SHOW COLUMNS",
		) {
			t.Errorf("unexpected query: %s", r.URL.Query().Get("q"))
		}

		columns := []string{
			"battery_temp_c",
			"battery_voltage",
			"motor_rpm",
			"odometer_km",
			"scooter_id",
			"status",
			"time",
		}

		for _, column := range columns {
			_, _ = fmt.Fprintf(w, `{"column_name":%q}`+"\n", column)
		}
	}))
	defer server.Close()

	readings, err := loadModelHistory(
		context.Background(),
		server.Client(),
		server.URL,
		"telemetry",
		"test-token",
	)

	if err != nil {
		t.Fatalf("expected legacy schema to be skipped, got error: %v", err)
	}

	if len(readings) != 0 {
		t.Fatalf("expected empty model history, got %d readings", len(readings))
	}
}

func TestLoadModelHistoryRejectsPartialSchema(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		columns := []string{
			"model_timestamp",
			"Motor_Temperature",
			"Battery_Temperature",
		}

		for _, column := range columns {
			_, _ = fmt.Fprintf(w, `{"column_name":%q}`+"\n", column)
		}
	}))
	defer server.Close()

	_, err := loadModelHistory(
		context.Background(),
		server.Client(),
		server.URL,
		"telemetry",
		"test-token",
	)

	if err == nil {
		t.Fatal("expected incomplete XModel schema error")
	}

	if !strings.Contains(err.Error(), "incomplete XModel schema") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMQTTIntakeAddsOnlyCompleteModelReadings(t *testing.T) {
	history := NewModelHistoryManager()
	queue := make(chan queuedTelemetry, 3)
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)

	complete := modelHistoryReading("SC-001", now, now.Add(time.Hour))
	legacy := Telemetry{
		ScooterID: "SC-001",
		Timestamp: now.Add(2 * time.Hour),
	}
	incomplete := modelHistoryReading(
		"SC-001",
		now.Add(15*time.Minute),
		now.Add(3*time.Hour),
	)
	incomplete.MotorTorque = nil

	for _, reading := range []Telemetry{complete, legacy, incomplete} {
		if !enqueueTelemetry(ctx, queue, history, nil, reading, nil) {
			t.Fatal("expected valid intake reading to be queued")
		}
	}

	if got := len(queue); got != 3 {
		t.Fatalf("queued readings = %d, want 3", got)
	}
	readings := history.Readings("SC-001")
	if len(readings) != 1 {
		t.Fatalf("model history length = %d, want only complete XModel reading", len(readings))
	}
	if !readings[0].ModelTimestamp.Equal(now) {
		t.Errorf("stored model timestamp = %s, want %s", readings[0].ModelTimestamp, now)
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
