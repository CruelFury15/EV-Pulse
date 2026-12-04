package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func validPredictionResult() PredictionResult {
	return PredictionResult{
		ScooterID:            "SC-PREDICTION",
		ModelTimestamp:       time.Date(2028, 6, 7, 8, 9, 0, 0, time.UTC),
		TelemetryTimestamp:   time.Date(2026, 12, 2, 9, 18, 29, 0, time.UTC),
		InferenceCompletedAt: time.Date(2026, 12, 2, 9, 18, 30, 123456789, time.UTC),
		VehicleID:            "SC-PREDICTION",
		RULPredictedHours:    120.5,
		RULConservativeHours: 96.25,
		FailureProbability:   0.125,
		IsCritical:           true,
		MaintenanceAlert:     false,
		AlertMessage:         `forecast "stable" \ verified`,
		ThresholdsUsed: PredictionThresholds{
			CriticalRULHours: 24,
			Classifier:       0.6,
			SafetyMargin:     12,
		},
	}
}

type predictionTestPoint struct {
	vehicleID string
	line      string
}

type predictionTestDatabase struct {
	mu               sync.Mutex
	queries          map[string]string
	lines            map[string]string
	vehicles         map[string]string
	points           map[string]predictionTestPoint
	writeAttempts    int
	successfulWrites int
	failedWrites     int
}

func newPredictionTestDatabase(results ...PredictionResult) *predictionTestDatabase {
	database := &predictionTestDatabase{
		queries:  make(map[string]string),
		lines:    make(map[string]string),
		vehicles: make(map[string]string),
		points:   make(map[string]predictionTestPoint),
	}
	for _, result := range results {
		key := predictionTestIdentity(result)
		database.queries[predictionExistsQuery(result)] = key
		database.vehicles[key] = result.VehicleID
		line, err := predictionLineProtocol(result)
		if err != nil {
			panic(err)
		}
		database.lines[line] = key
	}
	return database
}

func predictionTestIdentity(result PredictionResult) string {
	return fmt.Sprintf("%s|%d", result.VehicleID, result.ModelTimestamp.UnixNano())
}

func (database *predictionTestDatabase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v3/query_sql":
		query := r.URL.Query().Get("q")
		database.mu.Lock()
		key, knownQuery := database.queries[query]
		point, exists := database.points[key]
		database.mu.Unlock()
		if !knownQuery {
			http.Error(w, "unrecognized identity query", http.StatusBadRequest)
			return
		}
		if exists {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"vehicle_id":%q}`+"\n", point.vehicleID)
		}
	case r.Method == http.MethodPost && r.URL.Path == "/api/v3/write_lp":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		database.mu.Lock()
		database.writeAttempts++
		if database.failedWrites > 0 {
			database.failedWrites--
			database.mu.Unlock()
			http.Error(w, "temporary write failure", http.StatusServiceUnavailable)
			return
		}
		line := string(body)
		key, knownLine := database.lines[line]
		if !knownLine {
			database.mu.Unlock()
			http.Error(w, "unrecognized prediction point", http.StatusBadRequest)
			return
		}
		database.points[key] = predictionTestPoint{
			vehicleID: database.vehicles[key],
			line:      line,
		}
		database.successfulWrites++
		database.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func TestIsMissingPredictionTable(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       bool
	}{
		{
			name:       "missing prediction table",
			statusCode: http.StatusBadRequest,
			body:       "table 'public.iox.xmodel_predictions' not found",
			want:       true,
		},
		{
			name:       "prediction table does not exist",
			statusCode: http.StatusBadRequest,
			body:       "table xmodel_predictions does not exist",
			want:       true,
		},
		{
			name:       "unrelated missing table",
			statusCode: http.StatusBadRequest,
			body:       "table scooter_telemetry not found",
			want:       false,
		},
		{
			name:       "authentication failure",
			statusCode: http.StatusUnauthorized,
			body:       "xmodel_predictions not found",
			want:       false,
		},
		{
			name:       "unrelated query error",
			statusCode: http.StatusBadRequest,
			body:       "invalid SQL syntax",
			want:       false,
		},
		{
			name:       "successful response",
			statusCode: http.StatusOK,
			body:       "",
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isMissingPredictionTable(
				tt.statusCode,
				[]byte(tt.body),
			)

			if got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPredictionLineProtocol(t *testing.T) {
	result := validPredictionResult()
	result.VehicleID = "SC,= 01"
	result.ScooterID = result.VehicleID

	line, err := predictionLineProtocol(result)
	if err != nil {
		t.Fatalf("predictionLineProtocol: %v", err)
	}

	if !strings.HasPrefix(line, `xmodel_predictions,vehicle_id=SC\,\=\ 01 `) {
		t.Fatalf("line protocol has incorrect measurement or escaped tag: %s", line)
	}
	fields := []string{
		"rul_predicted_hours=120.5",
		"rul_conservative_hours=96.25",
		"failure_probability=0.125",
		"is_critical=true",
		"maintenance_alert=false",
		`alert_message="forecast \"stable\" \\ verified"`,
		"critical_rul_h=24",
		"cls_threshold=0.6",
		"safety_margin_h=12",
		`inference_completed_at="2026-12-02T09:18:30.123456789Z"`,
	}
	for _, field := range fields {
		if !strings.Contains(line, field) {
			t.Errorf("line protocol missing %q: %s", field, line)
		}
	}
	if !strings.HasSuffix(line, fmt.Sprintf(" %d", result.ModelTimestamp.UnixNano())) {
		t.Fatalf("point timestamp does not use ModelTimestamp: %s", line)
	}
	if result.InferenceCompletedAt.Equal(result.ModelTimestamp) {
		t.Fatal("actual inference completion time matches the model point timestamp")
	}
}

func TestEscapeTagEscapesAllLineProtocolTagCharacters(t *testing.T) {
	input := `scooter\one,two=three four`
	want := `scooter\\one\,two\=three\ four`
	if got := escapeTag(input); got != want {
		t.Fatalf("escapeTag(%q) = %q, want %q", input, got, want)
	}
}

func TestPredictionLineProtocolRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*PredictionResult)
	}{
		{"missing vehicle_id", func(r *PredictionResult) { r.VehicleID = "" }},
		{"missing model timestamp", func(r *PredictionResult) { r.ModelTimestamp = time.Time{} }},
		{"missing completion timestamp", func(r *PredictionResult) { r.InferenceCompletedAt = time.Time{} }},
		{"mismatched ids", func(r *PredictionResult) { r.VehicleID = "SC-OTHER" }},
		{"non-finite RUL", func(r *PredictionResult) { r.RULPredictedHours = math.NaN() }},
		{"non-finite conservative RUL", func(r *PredictionResult) { r.RULConservativeHours = math.Inf(1) }},
		{"non-finite probability", func(r *PredictionResult) { r.FailureProbability = math.Inf(-1) }},
		{"non-finite critical threshold", func(r *PredictionResult) { r.ThresholdsUsed.CriticalRULHours = math.NaN() }},
		{"non-finite classifier threshold", func(r *PredictionResult) { r.ThresholdsUsed.Classifier = math.Inf(1) }},
		{"non-finite safety margin", func(r *PredictionResult) { r.ThresholdsUsed.SafetyMargin = math.Inf(-1) }},
		{"invalid string field", func(r *PredictionResult) { r.AlertMessage = "bad\nmessage" }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := validPredictionResult()
			test.mutate(&result)
			if _, err := predictionLineProtocol(result); err == nil {
				t.Fatal("expected invalid prediction to be rejected")
			}
		})
	}
}

func TestInfluxPredictionWriterAndPersistenceMetrics(t *testing.T) {
	result := validPredictionResult()
	database := newPredictionTestDatabase(result)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if got := r.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
				t.Errorf("Content-Type = %q", got)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
				t.Errorf("Authorization = %q", got)
			}
		}
		database.ServeHTTP(w, r)
	}))
	defer server.Close()

	persister := NewPredictionPersister(
		NewInfluxPredictionWriter(
			server.Client(),
			server.URL+"/api/v3/write_lp?db=telemetry",
			"test-token",
		),
	)
	if err := persister.Persist(context.Background(), result); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	metrics := persister.Metrics()
	if metrics.Attempts != 1 || metrics.Succeeded != 1 || metrics.Failed != 0 {
		t.Fatalf("metrics = %+v, want one successful persistence", metrics)
	}
	database.mu.Lock()
	defer database.mu.Unlock()
	if database.writeAttempts != 1 || database.successfulWrites != 1 {
		t.Fatalf("write attempts/successes = %d/%d, want 1/1", database.writeAttempts, database.successfulWrites)
	}
}

func TestPredictionPersistenceFailureIsCounted(t *testing.T) {
	result := validPredictionResult()
	database := newPredictionTestDatabase(result)
	database.failedWrites = 1
	server := httptest.NewServer(database)
	defer server.Close()

	persister := NewPredictionPersister(
		NewInfluxPredictionWriter(
			server.Client(),
			server.URL+"/api/v3/write_lp?db=telemetry",
			"",
		),
	)
	err := persister.Persist(context.Background(), validPredictionResult())
	if err == nil || !strings.Contains(err.Error(), "InfluxDB prediction write returned 503") {
		t.Fatalf("Persist error = %v, want surfaced InfluxDB status", err)
	}
	if strings.Contains(err.Error(), "temporary write failure") {
		t.Fatalf("Persist error exposed the InfluxDB response body: %v", err)
	}
	metrics := persister.Metrics()
	if metrics.Attempts != 1 || metrics.Failed != 1 || metrics.Succeeded != 0 {
		t.Fatalf("metrics = %+v, want one failed persistence", metrics)
	}
	database.mu.Lock()
	defer database.mu.Unlock()
	if database.writeAttempts != 1 || database.successfulWrites != 0 {
		t.Fatalf("write attempts/successes = %d/%d, want 1/0", database.writeAttempts, database.successfulWrites)
	}
}

func TestInvalidPredictionIsRejectedBeforeInfluxWrite(t *testing.T) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	result := validPredictionResult()
	result.FailureProbability = math.NaN()
	persister := NewPredictionPersister(
		NewInfluxPredictionWriter(
			server.Client(),
			server.URL+"/api/v3/write_lp?db=telemetry",
			"",
		),
	)
	if err := persister.Persist(context.Background(), result); err == nil {
		t.Fatal("expected invalid prediction to fail before writing")
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Fatalf("InfluxDB requests = %d, want 0", got)
	}
	if metrics := persister.Metrics(); metrics.Failed != 1 {
		t.Fatalf("persistence metrics = %+v, want a counted failure", metrics)
	}
}

func TestPredictionIdempotencyUsesVehicleAndModelTimestamp(t *testing.T) {
	original := validPredictionResult()
	duplicate := original
	duplicate.RULPredictedHours = 999
	duplicate.InferenceCompletedAt = original.InferenceCompletedAt.Add(time.Hour)

	sameVehicleLaterTime := original
	sameVehicleLaterTime.ModelTimestamp = original.ModelTimestamp.Add(15 * time.Minute)
	differentVehicleSameTime := original
	differentVehicleSameTime.VehicleID = "SC-OTHER"
	differentVehicleSameTime.ScooterID = "SC-OTHER"

	database := newPredictionTestDatabase(
		original,
		duplicate,
		sameVehicleLaterTime,
		differentVehicleSameTime,
	)
	server := httptest.NewServer(database)
	defer server.Close()
	writer := NewInfluxPredictionWriter(
		server.Client(),
		server.URL+"/api/v3/write_lp?db=telemetry",
		"",
	)

	results := []PredictionResult{original, duplicate, sameVehicleLaterTime, differentVehicleSameTime}
	for i, result := range results {
		currentWriter := writer
		if i == 1 {
			currentWriter = NewInfluxPredictionWriter(
				server.Client(),
				server.URL+"/api/v3/write_lp?db=telemetry",
				"",
			)
		}
		written, err := currentWriter.WritePrediction(context.Background(), result)
		if err != nil {
			t.Fatalf("WritePrediction(%s, %s): %v", result.VehicleID, result.ModelTimestamp, err)
		}
		if want := i != 1; written != want {
			t.Errorf("WritePrediction(%d) written = %t, want %t", i, written, want)
		}
	}

	database.mu.Lock()
	defer database.mu.Unlock()
	if database.successfulWrites != 3 {
		t.Fatalf("successful writes = %d, want 3 distinct identities", database.successfulWrites)
	}
	originalPoint := database.points[predictionTestIdentity(original)]
	originalLine, err := predictionLineProtocol(original)
	if err != nil {
		t.Fatal(err)
	}
	if originalPoint.line != originalLine {
		t.Fatalf("duplicate changed original point:\n got %s\nwant %s", originalPoint.line, originalLine)
	}
}

func TestPredictionRetryAfterTransientWriteFailure(t *testing.T) {
	firstAttempt := validPredictionResult()
	retryResult := firstAttempt
	retryResult.RULPredictedHours = 111
	duplicateAfterRetry := retryResult
	duplicateAfterRetry.RULPredictedHours = 222

	database := newPredictionTestDatabase(firstAttempt, retryResult, duplicateAfterRetry)
	database.failedWrites = 1
	server := httptest.NewServer(database)
	defer server.Close()
	writer := NewInfluxPredictionWriter(
		server.Client(),
		server.URL+"/api/v3/write_lp?db=telemetry",
		"",
	)

	if written, err := writer.WritePrediction(context.Background(), firstAttempt); err == nil || written {
		t.Fatal("expected transient write failure")
	}
	if written, err := writer.WritePrediction(context.Background(), retryResult); err != nil || !written {
		t.Fatalf("retry after transient failure: %v", err)
	}
	restartedWriter := NewInfluxPredictionWriter(
		server.Client(),
		server.URL+"/api/v3/write_lp?db=telemetry",
		"",
	)
	if written, err := restartedWriter.WritePrediction(context.Background(), duplicateAfterRetry); err != nil || written {
		t.Fatalf("duplicate after retry: %v", err)
	}

	database.mu.Lock()
	defer database.mu.Unlock()
	if database.writeAttempts != 2 || database.successfulWrites != 1 {
		t.Fatalf("write attempts/successes = %d/%d, want 2/1", database.writeAttempts, database.successfulWrites)
	}
	wantLine, err := predictionLineProtocol(retryResult)
	if err != nil {
		t.Fatal(err)
	}
	point := database.points[predictionTestIdentity(firstAttempt)]
	if point.line != wantLine {
		t.Fatalf("retry duplicate changed stored result:\n got %s\nwant %s", point.line, wantLine)
	}
}

func TestConcurrentDuplicatePredictionWritesPersistOnce(t *testing.T) {
	const duplicateCount = 16
	results := make([]PredictionResult, duplicateCount)
	for i := range results {
		results[i] = validPredictionResult()
		results[i].RULPredictedHours += float64(i)
	}
	database := newPredictionTestDatabase(results...)
	server := httptest.NewServer(database)
	defer server.Close()
	writer := NewInfluxPredictionWriter(
		server.Client(),
		server.URL+"/api/v3/write_lp?db=telemetry",
		"",
	)

	start := make(chan struct{})
	type writeOutcome struct {
		written bool
		err     error
	}
	outcomes := make(chan writeOutcome, duplicateCount)
	var wait sync.WaitGroup
	for _, result := range results {
		result := result
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			written, err := writer.WritePrediction(context.Background(), result)
			outcomes <- writeOutcome{written: written, err: err}
		}()
	}
	close(start)
	wait.Wait()
	close(outcomes)
	writtenCount := 0
	for outcome := range outcomes {
		if outcome.err != nil {
			t.Errorf("concurrent duplicate write: %v", outcome.err)
		}
		if outcome.written {
			writtenCount++
		}
	}
	if writtenCount != 1 {
		t.Errorf("newly written outcomes = %d, want 1", writtenCount)
	}

	database.mu.Lock()
	defer database.mu.Unlock()
	if database.successfulWrites != 1 {
		t.Fatalf("successful writes = %d, want 1", database.successfulWrites)
	}
	point := database.points[predictionTestIdentity(results[0])]
	matched := false
	for _, result := range results {
		line, err := predictionLineProtocol(result)
		if err != nil {
			t.Fatal(err)
		}
		if point.line == line {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("stored point is not one of the concurrent candidate results: %s", point.line)
	}
}

func TestPredictionEventJSONCarriesTelemetryTimestampSeparately(t *testing.T) {
	result := validPredictionResult()
	payload, err := json.Marshal(newPredictionEvent(result))
	if err != nil {
		t.Fatalf("marshal prediction event: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal prediction event: %v", err)
	}
	want := map[string]string{
		"telemetry_timestamp":    result.TelemetryTimestamp.Format(time.RFC3339Nano),
		"model_timestamp":        result.ModelTimestamp.Format(time.RFC3339Nano),
		"inference_completed_at": result.InferenceCompletedAt.Format(time.RFC3339Nano),
	}
	for key, value := range want {
		if decoded[key] != value {
			t.Fatalf("%s = %v, want %s; payload %s", key, decoded[key], value, payload)
		}
	}

	result.TelemetryTimestamp = time.Time{}
	payload, err = json.Marshal(newPredictionEvent(result))
	if err != nil {
		t.Fatalf("marshal prediction event without telemetry time: %v", err)
	}
	if strings.Contains(string(payload), "telemetry_timestamp") {
		t.Fatalf("unknown telemetry time should be omitted: %s", payload)
	}
}

func TestPredictionLineProtocolDoesNotPersistTelemetryTimestamp(t *testing.T) {
	line, err := predictionLineProtocol(validPredictionResult())
	if err != nil {
		t.Fatalf("predictionLineProtocol: %v", err)
	}
	if strings.Contains(line, "telemetry_timestamp") {
		t.Fatalf("prediction schema changed: %s", line)
	}
}
