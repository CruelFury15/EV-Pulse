package main

import (
	"context"
	"encoding/json"
	"errors"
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

func inferenceTestConfig(endpoint string) InferenceConfig {
	config := defaultInferenceConfig()
	config.Endpoint = endpoint
	config.RequestTimeout = time.Second
	config.InitialBackoff = time.Millisecond
	config.MaxBackoff = 5 * time.Millisecond
	return config
}

func TestInferenceRequestUsesConfiguredServiceToken(t *testing.T) {
	const serviceToken = "test-xmodel-service-token-for-request"
	authorization := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	config := inferenceTestConfig(server.URL + "/predict")
	config.Token = serviceToken
	scheduler, err := NewInferenceScheduler(config, NewModelHistoryManager(), nil)
	if err != nil {
		t.Fatalf("NewInferenceScheduler: %v", err)
	}
	defer scheduler.client.CloseIdleConnections()

	_, _, requestErr := scheduler.requestPrediction(
		context.Background(),
		"SC-001",
		[]byte(`{}`),
	)
	if requestErr == nil {
		t.Fatal("expected the test response to be rejected")
	}
	if authorization != "Bearer "+serviceToken {
		t.Fatalf("Authorization header was not set correctly")
	}
}

func startInferenceTestScheduler(
	t *testing.T,
	config InferenceConfig,
	history *ModelHistoryManager,
	results chan PredictionResult,
) *InferenceScheduler {
	t.Helper()
	scheduler, err := NewInferenceScheduler(config, history, func(result PredictionResult) {
		if results != nil {
			results <- result
		}
	})
	if err != nil {
		t.Fatalf("NewInferenceScheduler: %v", err)
	}
	if err := scheduler.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := scheduler.Stop(ctx); err != nil {
			t.Errorf("scheduler cleanup: %v", err)
		}
	})
	return scheduler
}

func addInferenceHistory(
	t *testing.T,
	history *ModelHistoryManager,
	scooterID string,
	count int,
	modelStart time.Time,
	eventStart time.Time,
) {
	t.Helper()
	for i := 0; i < count; i++ {
		modelTimestamp := modelStart.Add(time.Duration(i) * 15 * time.Minute)
		eventTimestamp := eventStart.Add(time.Duration(i) * 15 * time.Minute)
		if !history.Add(modelHistoryReading(scooterID, modelTimestamp, eventTimestamp)) {
			t.Fatalf("failed to add history reading %d for %s", i, scooterID)
		}
	}
}

func predictionResponse(vehicleID string) string {
	return fmt.Sprintf(`{
		"vehicle_id":%q,
		"rul_predicted_hours":120.5,
		"rul_conservative_hours":96.25,
		"failure_probability":0.72,
		"is_critical":true,
		"maintenance_alert":true,
		"alert_message":"schedule maintenance",
		"thresholds_used":{
			"critical_rul_h":24,
			"cls_threshold":0.6,
			"safety_margin_h":24
		}
	}`, vehicleID)
}

func waitForInferenceResults(t *testing.T, results <-chan PredictionResult, count int) []PredictionResult {
	t.Helper()
	collected := make([]PredictionResult, 0, count)
	timeout := time.After(2 * time.Second)
	for len(collected) < count {
		select {
		case result := <-results:
			collected = append(collected, result)
		case <-timeout:
			t.Fatalf("received %d of %d inference results", len(collected), count)
		}
	}
	return collected
}

func waitForInferenceMetric(t *testing.T, scheduler *InferenceScheduler, predicate func(InferenceMetrics) bool) InferenceMetrics {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		metrics := scheduler.Metrics()
		if predicate(metrics) {
			return metrics
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("inference metrics did not reach expected state: %+v", scheduler.Metrics())
	return InferenceMetrics{}
}

func TestInferenceEligibilityAndPythonRequestContract(t *testing.T) {
	actualStart := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	modelStart := time.Date(2028, 6, 7, 8, 9, 0, 0, time.UTC)
	requestChecked := make(chan error, 1)
	responseStarted := make(chan time.Time, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/predict" {
			requestChecked <- fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected endpoint", http.StatusNotFound)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json" {
			requestChecked <- fmt.Errorf("unexpected headers: %+v", r.Header)
			http.Error(w, "unexpected headers", http.StatusBadRequest)
			return
		}
		var payload struct {
			VehicleID string `json:"vehicle_id"`
			Readings  []struct {
				Timestamp          time.Time       `json:"Timestamp"`
				ModelTimestamp     json.RawMessage `json:"model_timestamp"`
				MotorTemperature   float64         `json:"Motor_Temperature"`
				BatteryTemperature float64         `json:"Battery_Temperature"`
				MotorVibration     float64         `json:"Motor_Vibration"`
				SoH                float64         `json:"SoH"`
				PowerConsumption   float64         `json:"Power_Consumption"`
				LoadWeight         float64         `json:"Load_Weight"`
				MotorTorque        float64         `json:"Motor_Torque"`
				BrakePadWear       float64         `json:"Brake_Pad_Wear"`
			} `json:"readings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			requestChecked <- err
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if payload.VehicleID != "SC-ELIGIBLE" || len(payload.Readings) != 97 {
			requestChecked <- fmt.Errorf("request vehicle/history = %s/%d", payload.VehicleID, len(payload.Readings))
			http.Error(w, "invalid history", http.StatusBadRequest)
			return
		}
		if len(payload.Readings[0].ModelTimestamp) != 0 {
			requestChecked <- fmt.Errorf("unexpected model_timestamp field")
			http.Error(w, "unexpected model_timestamp", http.StatusBadRequest)
			return
		}
		const cycle = 15 * time.Minute
		for i, apiReading := range payload.Readings {
			modelTimestamp := modelStart.Add(time.Duration(i) * cycle)
			eventTimestamp := actualStart.Add(time.Duration(i) * cycle)
			if !apiReading.Timestamp.Equal(modelTimestamp) {
				requestChecked <- fmt.Errorf(
					"reading %d API Timestamp = %s, want ModelTimestamp %s",
					i,
					apiReading.Timestamp,
					modelTimestamp,
				)
				http.Error(w, "incorrect timestamp", http.StatusBadRequest)
				return
			}
			if apiReading.Timestamp.Equal(eventTimestamp) {
				requestChecked <- fmt.Errorf("reading %d used actual event timestamp", i)
				http.Error(w, "incorrect timestamp source", http.StatusBadRequest)
				return
			}
			if i > 0 && apiReading.Timestamp.Sub(payload.Readings[i-1].Timestamp) != cycle {
				requestChecked <- fmt.Errorf("reading %d is not 15 minutes after its predecessor", i)
				http.Error(w, "incorrect timestamp interval", http.StatusBadRequest)
				return
			}

			expected := modelHistoryReading("SC-ELIGIBLE", modelTimestamp, eventTimestamp)
			measurements := []struct {
				name string
				got  float64
				want float64
			}{
				{"Motor_Temperature", apiReading.MotorTemperature, *expected.MotorTemperature},
				{"Battery_Temperature", apiReading.BatteryTemperature, *expected.BatteryTemperature},
				{"Motor_Vibration", apiReading.MotorVibration, *expected.MotorVibration},
				{"SoH", apiReading.SoH, *expected.SoH},
				{"Power_Consumption", apiReading.PowerConsumption, *expected.PowerConsumption},
				{"Load_Weight", apiReading.LoadWeight, *expected.LoadWeight},
				{"Motor_Torque", apiReading.MotorTorque, *expected.MotorTorque},
				{"Brake_Pad_Wear", apiReading.BrakePadWear, *expected.BrakePadWear},
			}
			for _, measurement := range measurements {
				if measurement.got != measurement.want {
					requestChecked <- fmt.Errorf(
						"reading %d %s = %v, want %v",
						i,
						measurement.name,
						measurement.got,
						measurement.want,
					)
					http.Error(w, "incorrect measurement", http.StatusBadRequest)
					return
				}
			}
		}
		requestChecked <- nil
		w.Header().Set("Content-Type", "application/json")
		responseStarted <- time.Now()
		_, _ = w.Write([]byte(predictionResponse(payload.VehicleID)))
	}))
	defer server.Close()

	history := NewModelHistoryManager()
	results := make(chan PredictionResult, 1)
	scheduler := startInferenceTestScheduler(
		t,
		inferenceTestConfig(server.URL+"/predict"),
		history,
		results,
	)

	for i := 0; i < 96; i++ {
		reading := modelHistoryReading(
			"SC-ELIGIBLE",
			modelStart.Add(time.Duration(i)*15*time.Minute),
			actualStart.Add(time.Duration(i)*15*time.Minute),
		)
		if !addModelReading(history, scheduler, reading) {
			t.Fatalf("history reading %d was rejected", i)
		}
	}
	if got := scheduler.Schedule("SC-ELIGIBLE"); got != InferenceNotEligible {
		t.Fatalf("schedule outcome with 96 readings = %q, want not_eligible", got)
	}
	if got := scheduler.Metrics().JobsScheduled; got != 0 {
		t.Fatalf("scheduled jobs with 96 readings = %d, want 0", got)
	}

	reading := modelHistoryReading("SC-ELIGIBLE", modelStart.Add(96*15*time.Minute), actualStart.Add(96*15*time.Minute))
	if !addModelReading(history, scheduler, reading) {
		t.Fatal("97th complete reading was rejected")
	}
	duplicate := modelHistoryReading("SC-ELIGIBLE", *reading.ModelTimestamp, reading.Timestamp.Add(time.Second))
	if addModelReading(history, scheduler, duplicate) {
		t.Fatal("duplicate model timestamp was accepted")
	}
	incomplete := modelHistoryReading(
		"SC-ELIGIBLE",
		modelStart.Add(97*15*time.Minute),
		actualStart.Add(97*15*time.Minute),
	)
	incomplete.MotorTorque = nil
	if addModelReading(history, scheduler, incomplete) {
		t.Fatal("incomplete model reading was accepted")
	}
	if addModelReading(history, scheduler, Telemetry{
		ScooterID: "SC-ELIGIBLE",
		Timestamp: actualStart.Add(98 * 15 * time.Minute),
	}) {
		t.Fatal("legacy reading was accepted as model history")
	}

	result := waitForInferenceResults(t, results, 1)[0]
	if err := <-requestChecked; err != nil {
		t.Fatal(err)
	}
	if result.InferenceCompletedAt.IsZero() ||
		result.InferenceCompletedAt.Before(<-responseStarted) ||
		result.InferenceCompletedAt.Equal(result.ModelTimestamp) {
		t.Fatalf(
			"inference completion time = %s, want actual completion time separate from model timestamp",
			result.InferenceCompletedAt,
		)
	}
	if !result.TelemetryTimestamp.Equal(reading.Timestamp) ||
		result.TelemetryTimestamp.Equal(result.ModelTimestamp) {
		t.Fatalf(
			"telemetry timestamp = %s, want actual event time %s of the latest reading",
			result.TelemetryTimestamp,
			reading.Timestamp,
		)
	}
	if result.ScooterID != "SC-ELIGIBLE" ||
		!result.ModelTimestamp.Equal(*reading.ModelTimestamp) ||
		result.VehicleID != "SC-ELIGIBLE" ||
		result.RULPredictedHours != 120.5 ||
		result.ThresholdsUsed.Classifier != 0.6 {
		t.Fatalf("decoded prediction result does not match response: %+v", result)
	}
	if got := history.Count("SC-ELIGIBLE"); got != 97 {
		t.Fatalf("model history length = %d, want 97", got)
	}
}

func TestSuccessfulInferencePersistsPrediction(t *testing.T) {
	modelStart := time.Date(2028, 6, 7, 8, 9, 0, 0, time.UTC)
	pointWritten := make(chan string, 1)
	persisted := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/predict":
			_, _ = w.Write([]byte(predictionResponse("SC-PERSIST")))
		case "/api/v3/query_sql":
			w.WriteHeader(http.StatusOK)
		case "/api/v3/write_lp":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pointWritten <- string(body)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	persister := NewPredictionPersister(
		NewInfluxPredictionWriter(
			server.Client(),
			server.URL+"/api/v3/write_lp?db=telemetry",
			"test-token",
		),
	)
	history := NewModelHistoryManager()
	addInferenceHistory(
		t,
		history,
		"SC-PERSIST",
		minimumInferenceHistory,
		modelStart,
		time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
	)
	scheduler := startInferenceTestScheduler(
		t,
		inferenceTestConfig(server.URL+"/predict"),
		history,
		nil,
	)
	scheduler.handler = func(result PredictionResult) {
		persisted <- persister.Persist(context.Background(), result)
	}

	if got := scheduler.Schedule("SC-PERSIST"); got != InferenceScheduled {
		t.Fatalf("Schedule = %q, want %q", got, InferenceScheduled)
	}
	select {
	case err := <-persisted:
		if err != nil {
			t.Fatalf("persist successful inference: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("inference result was not persisted")
	}

	var line string
	select {
	case line = <-pointWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("InfluxDB did not receive a prediction point")
	}
	if !strings.HasPrefix(line, "xmodel_predictions,vehicle_id=SC-PERSIST ") {
		t.Fatalf("unexpected prediction point: %s", line)
	}
	for _, field := range []string{
		"rul_predicted_hours=120.5",
		"rul_conservative_hours=96.25",
		"failure_probability=0.72",
		"is_critical=true",
		"maintenance_alert=true",
		`alert_message="schedule maintenance"`,
		"critical_rul_h=24",
		"cls_threshold=0.6",
		"safety_margin_h=24",
		`inference_completed_at="`,
	} {
		if !strings.Contains(line, field) {
			t.Errorf("prediction point missing %q: %s", field, line)
		}
	}
	if !strings.HasSuffix(line, fmt.Sprintf(" %d", modelStart.Add(
		time.Duration(minimumInferenceHistory-1)*15*time.Minute,
	).UnixNano())) {
		t.Errorf("point timestamp does not use latest model timestamp: %s", line)
	}
	if metrics := persister.Metrics(); metrics.Attempts != 1 ||
		metrics.Succeeded != 1 || metrics.Failed != 0 {
		t.Errorf("persistence metrics = %+v, want one successful write", metrics)
	}
}

type blockingPredictionWriter struct {
	started chan struct{}
	release <-chan struct{}
	err     error
	once    sync.Once
}

func (w *blockingPredictionWriter) WritePrediction(
	ctx context.Context,
	_ PredictionResult,
) (bool, error) {
	w.once.Do(func() { close(w.started) })
	select {
	case <-w.release:
		return w.err == nil, w.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

type predictionWriteOutcome struct {
	written bool
	err     error
}

type scriptedPredictionWriter struct {
	outcomes []predictionWriteOutcome
	calls    int
}

func (w *scriptedPredictionWriter) WritePrediction(
	context.Context,
	PredictionResult,
) (bool, error) {
	if w.calls >= len(w.outcomes) {
		return false, errors.New("unexpected prediction write")
	}
	outcome := w.outcomes[w.calls]
	w.calls++
	return outcome.written, outcome.err
}

func addPredictionTestClient(hub *Hub, buffer int) *Client {
	client := &Client{
		send:           make(chan Telemetry, buffer),
		predictionSend: make(chan PredictionEvent, buffer),
		done:           make(chan struct{}),
	}
	hub.mu.Lock()
	hub.clients[client] = struct{}{}
	hub.mu.Unlock()
	return client
}

func TestPersistAndBroadcastPredictionOnlyWhenNewlyWritten(t *testing.T) {
	hub := NewHub()
	client := addPredictionTestClient(hub, 4)
	writer := &scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{
			{written: true},
			{written: false},
		},
	}
	persister := NewPredictionPersister(writer)
	result := validPredictionResult()

	written, slowClients, err := persistAndBroadcastPrediction(
		context.Background(), persister, hub, result,
	)
	if err != nil || !written || slowClients != 0 {
		t.Fatalf("new prediction result = %t, %d, %v; want true, 0, nil", written, slowClients, err)
	}

	duplicate := result
	duplicate.RULPredictedHours = 999
	written, slowClients, err = persistAndBroadcastPrediction(
		context.Background(), persister, hub, duplicate,
	)
	if err != nil || written || slowClients != 0 {
		t.Fatalf("duplicate prediction result = %t, %d, %v; want false, 0, nil", written, slowClients, err)
	}

	if got := len(client.predictionSend); got != 1 {
		t.Fatalf("queued prediction events = %d, want exactly 1", got)
	}
	event := <-client.predictionSend
	if event.EventType != PredictionEventType ||
		event.SchemaVersion != PredictionEventSchemaVersion ||
		event.VehicleID != result.VehicleID ||
		event.RULPredictedHours != result.RULPredictedHours ||
		event.RULConservativeHours != result.RULConservativeHours ||
		event.FailureProbability != result.FailureProbability ||
		event.IsCritical != result.IsCritical ||
		event.ThresholdsUsed != result.ThresholdsUsed ||
		!event.ModelTimestamp.Equal(result.ModelTimestamp) ||
		event.TelemetryTimestamp == nil ||
		!event.TelemetryTimestamp.Equal(result.TelemetryTimestamp) ||
		!event.InferenceCompletedAt.Equal(result.InferenceCompletedAt) {
		t.Fatalf("prediction event does not match persisted result: %+v", event)
	}
	if event.ModelTimestamp.Equal(event.InferenceCompletedAt) {
		t.Fatal("model and operational timestamps should remain distinct")
	}
	if got := len(hub.Snapshot()); got != 0 {
		t.Fatalf("prediction broadcast changed telemetry snapshot; got %d items", got)
	}
	if metrics := persister.Metrics(); metrics.Attempts != 2 ||
		metrics.Succeeded != 2 || metrics.Failed != 0 {
		t.Fatalf("persistence metrics = %+v, want two successful persistence outcomes", metrics)
	}
}

func TestPersistFailureDoesNotBroadcastPrediction(t *testing.T) {
	hub := NewHub()
	client := addPredictionTestClient(hub, 1)
	writeFailure := errors.New("controlled InfluxDB failure")
	persister := NewPredictionPersister(&scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{{err: writeFailure}},
	})

	written, slowClients, err := persistAndBroadcastPrediction(
		context.Background(), persister, hub, validPredictionResult(),
	)
	if written || slowClients != 0 || !errors.Is(err, writeFailure) {
		t.Fatalf("failed persistence result = %t, %d, %v", written, slowClients, err)
	}
	if got := len(client.predictionSend); got != 0 {
		t.Fatalf("queued events after failed persistence = %d, want 0", got)
	}
	if metrics := persister.Metrics(); metrics.Failed != 1 || metrics.Succeeded != 0 {
		t.Fatalf("persistence metrics = %+v, want one failure", metrics)
	}
}

func TestSlowClientDoesNotUndoPersistedPrediction(t *testing.T) {
	hub := NewHub()
	client := addPredictionTestClient(hub, 1)
	client.predictionSend <- PredictionEvent{EventType: "queued"}
	persister := NewPredictionPersister(&scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{{written: true}},
	})

	written, slowClients, err := persistAndBroadcastPrediction(
		context.Background(), persister, hub, validPredictionResult(),
	)
	if err != nil || !written || slowClients != 1 {
		t.Fatalf("persist/broadcast result = %t, %d, %v; want true, 1, nil", written, slowClients, err)
	}
	select {
	case <-client.done:
	default:
		t.Fatal("slow client was not shut down")
	}
	if metrics := persister.Metrics(); metrics.Succeeded != 1 || metrics.Failed != 0 {
		t.Fatalf("persistence metrics = %+v, want successful persistence", metrics)
	}
}

func TestInvalidPredictionDoesNotBroadcast(t *testing.T) {
	hub := NewHub()
	client := addPredictionTestClient(hub, 1)
	writer := &scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{{written: true}},
	}
	persister := NewPredictionPersister(writer)
	result := validPredictionResult()
	result.FailureProbability = math.NaN()

	written, _, err := persistAndBroadcastPrediction(
		context.Background(), persister, hub, result,
	)
	if written || err == nil {
		t.Fatalf("invalid result = %t, %v; want validation failure", written, err)
	}
	if writer.calls != 0 {
		t.Fatalf("writer calls = %d, want 0 for invalid result", writer.calls)
	}
	if got := len(client.predictionSend); got != 0 {
		t.Fatalf("queued events after invalid prediction = %d, want 0", got)
	}
}

func TestInferenceFailureDoesNotBroadcastPrediction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "inference unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	hub := NewHub()
	client := addPredictionTestClient(hub, 1)
	writer := &scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{{written: true}},
	}
	persister := NewPredictionPersister(writer)
	history := NewModelHistoryManager()
	modelStart := time.Date(2028, 6, 7, 8, 9, 0, 0, time.UTC)
	addInferenceHistory(
		t,
		history,
		"SC-INFERENCE-FAIL",
		minimumInferenceHistory,
		modelStart,
		time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
	)
	scheduler := startInferenceTestScheduler(
		t,
		inferenceTestConfig(server.URL+"/predict"),
		history,
		nil,
	)
	scheduler.handler = func(result PredictionResult) {
		_, _, _ = persistAndBroadcastPrediction(
			context.Background(), persister, hub, result,
		)
	}

	if got := scheduler.Schedule("SC-INFERENCE-FAIL"); got != InferenceScheduled {
		t.Fatalf("Schedule = %q, want %q", got, InferenceScheduled)
	}
	metrics := waitForInferenceMetric(t, scheduler, func(m InferenceMetrics) bool {
		return m.Failed == 1
	})
	if metrics.Successful != 0 {
		t.Fatalf("inference metrics = %+v, want failed inference only", metrics)
	}
	if writer.calls != 0 || len(client.predictionSend) != 0 {
		t.Fatalf("failed inference called writer %d times and queued %d events", writer.calls, len(client.predictionSend))
	}
}

func TestPersistenceFailureIsSeparateAndDoesNotHoldInferenceLocks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(predictionResponse("SC-LOCKS")))
	}))
	defer server.Close()

	modelStart := time.Date(2028, 6, 7, 8, 9, 0, 0, time.UTC)
	history := NewModelHistoryManager()
	addInferenceHistory(
		t,
		history,
		"SC-LOCKS",
		minimumInferenceHistory,
		modelStart,
		time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
	)

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseWriter()
	writeFailure := errors.New("controlled prediction write failure")
	writer := &blockingPredictionWriter{
		started: make(chan struct{}),
		release: release,
		err:     writeFailure,
	}
	persister := NewPredictionPersister(writer)
	persisted := make(chan error, 1)
	scheduler := startInferenceTestScheduler(
		t,
		inferenceTestConfig(server.URL+"/predict"),
		history,
		nil,
	)
	scheduler.handler = func(result PredictionResult) {
		persisted <- persister.Persist(context.Background(), result)
	}

	if got := scheduler.Schedule("SC-LOCKS"); got != InferenceScheduled {
		t.Fatalf("Schedule = %q, want %q", got, InferenceScheduled)
	}
	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("prediction writer did not start")
	}

	operations := make(chan struct{}, 3)
	go func() {
		_ = scheduler.Metrics()
		operations <- struct{}{}
	}()
	go func() {
		_ = history.Count("SC-LOCKS")
		operations <- struct{}{}
	}()
	go func() {
		_ = persister.Metrics()
		operations <- struct{}{}
	}()
	for i := 0; i < cap(operations); i++ {
		select {
		case <-operations:
		case <-time.After(2 * time.Second):
			t.Fatal("a metrics/history operation blocked while persistence was in progress")
		}
	}

	releaseWriter()
	select {
	case err := <-persisted:
		if !errors.Is(err, writeFailure) {
			t.Fatalf("persistence error = %v, want controlled write failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("persistence result was not returned")
	}

	if metrics := persister.Metrics(); metrics.Failed != 1 || metrics.Succeeded != 0 {
		t.Errorf("persistence metrics = %+v, want one failed write", metrics)
	}
	if metrics := scheduler.Metrics(); metrics.Successful != 1 || metrics.Failed != 0 {
		t.Errorf("inference metrics = %+v, want successful inference and no inference failure", metrics)
	}
}

func TestInferenceQueueSaturationIsObservableAndRecovers(t *testing.T) {
	started := make(chan string, 3)
	release := map[string]chan struct{}{
		"SC-A": make(chan struct{}),
		"SC-B": make(chan struct{}),
		"SC-C": make(chan struct{}),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			VehicleID string `json:"vehicle_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		started <- payload.VehicleID
		<-release[payload.VehicleID]
		_, _ = w.Write([]byte(predictionResponse(payload.VehicleID)))
	}))
	defer server.Close()

	history := NewModelHistoryManager()
	modelStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"SC-A", "SC-B", "SC-C"} {
		addInferenceHistory(t, history, id, 97, modelStart, modelStart)
	}
	config := inferenceTestConfig(server.URL + "/predict")
	config.Workers = 1
	config.QueueCapacity = 1
	scheduler := startInferenceTestScheduler(t, config, history, nil)

	if got := scheduler.Schedule("SC-A"); got != InferenceScheduled {
		t.Fatalf("schedule A = %q", got)
	}
	if got := <-started; got != "SC-A" {
		t.Fatalf("first worker started %s, want SC-A", got)
	}
	if got := scheduler.Schedule("SC-B"); got != InferenceScheduled {
		t.Fatalf("schedule B = %q", got)
	}
	if got := scheduler.Schedule("SC-C"); got != InferenceRejected {
		t.Fatalf("schedule C under saturation = %q, want rejected", got)
	}
	metrics := scheduler.Metrics()
	if metrics.QueueSaturated != 1 || metrics.QueueDepth != 1 {
		t.Fatalf("saturation metrics = %+v", metrics)
	}

	close(release["SC-A"])
	if got := <-started; got != "SC-B" {
		t.Fatalf("second worker started %s, want SC-B", got)
	}
	if got := scheduler.Schedule("SC-C"); got != InferenceScheduled {
		t.Fatalf("schedule C after capacity became available = %q", got)
	}
	close(release["SC-B"])
	close(release["SC-C"])
	waitForInferenceMetric(t, scheduler, func(m InferenceMetrics) bool {
		return m.Successful == 3 && m.QueueDepth == 0
	})
}

func TestInferenceCoalescesLatestStateWithoutSameScooterConcurrency(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	requestLengths := make(chan int, 3)
	var active int32
	var maxActive int32
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := atomic.AddInt32(&active, 1)
		for {
			previous := atomic.LoadInt32(&maxActive)
			if current <= previous || atomic.CompareAndSwapInt32(&maxActive, previous, current) {
				break
			}
		}
		defer atomic.AddInt32(&active, -1)
		var payload struct {
			Readings []json.RawMessage `json:"readings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestLengths <- len(payload.Readings)
		if atomic.AddInt32(&requests, 1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		_, _ = w.Write([]byte(predictionResponse("SC-COALESCE")))
	}))
	defer server.Close()

	history := NewModelHistoryManager()
	modelStart := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	eventStart := modelStart.Add(-365 * 24 * time.Hour)
	addInferenceHistory(t, history, "SC-COALESCE", 97, modelStart, eventStart)
	results := make(chan PredictionResult, 2)
	config := inferenceTestConfig(server.URL + "/predict")
	config.Workers = 2
	scheduler := startInferenceTestScheduler(t, config, history, results)
	if got := scheduler.Schedule("SC-COALESCE"); got != InferenceScheduled {
		t.Fatalf("initial schedule = %q", got)
	}
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first inference did not start")
	}

	for i := 97; i < 99; i++ {
		reading := modelHistoryReading(
			"SC-COALESCE",
			modelStart.Add(time.Duration(i)*15*time.Minute),
			eventStart.Add(time.Duration(i)*15*time.Minute),
		)
		if !addModelReading(history, scheduler, reading) {
			t.Fatalf("new reading %d was rejected", i)
		}
	}
	close(releaseFirst)

	waitForInferenceResults(t, results, 2)
	firstCount := <-requestLengths
	secondCount := <-requestLengths
	if firstCount != 97 || secondCount != 99 {
		t.Fatalf("request history lengths = %d, %d; want 97 then latest 99", firstCount, secondCount)
	}
	if got := atomic.LoadInt32(&maxActive); got != 1 {
		t.Fatalf("concurrent requests for the same scooter = %d, want 1", got)
	}
	if got := scheduler.Metrics().JobsCoalesced; got != 2 {
		t.Fatalf("coalesced jobs = %d, want 2", got)
	}

	scheduler.Schedule("SC-COALESCE")
	waitForInferenceMetric(t, scheduler, func(m InferenceMetrics) bool {
		return m.StaleJobs == 1
	})
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Fatalf("duplicate successful model timestamp caused %d API requests, want 2", got)
	}
}

func TestInferenceWorkersProcessDifferentScootersConcurrently(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			VehicleID string `json:"vehicle_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		started <- payload.VehicleID
		<-release
		_, _ = w.Write([]byte(predictionResponse(payload.VehicleID)))
	}))
	defer server.Close()

	history := NewModelHistoryManager()
	modelStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	addInferenceHistory(t, history, "SC-A", 97, modelStart, modelStart)
	addInferenceHistory(t, history, "SC-B", 97, modelStart, modelStart)
	results := make(chan PredictionResult, 2)
	config := inferenceTestConfig(server.URL + "/predict")
	config.Workers = 2
	scheduler := startInferenceTestScheduler(t, config, history, results)

	scheduler.Schedule("SC-A")
	scheduler.Schedule("SC-B")
	seen := map[string]bool{}
	for range 2 {
		select {
		case scooterID := <-started:
			seen[scooterID] = true
		case <-time.After(2 * time.Second):
			t.Fatal("different scooter jobs did not run concurrently")
		}
	}
	if !seen["SC-A"] || !seen["SC-B"] {
		t.Fatalf("concurrent scooter requests = %v", seen)
	}
	close(release)
	waitForInferenceResults(t, results, 2)
}

func TestInferenceRetriesTransientFailuresAndStopsOnPermanentFailures(t *testing.T) {
	tests := []struct {
		name         string
		statuses     []int
		response     string
		maxAttempts  int
		wantAttempts uint64
		wantRetries  uint64
		wantSuccess  uint64
		wantFailures uint64
	}{
		{
			name:         "retry then succeed",
			statuses:     []int{http.StatusServiceUnavailable, http.StatusOK},
			response:     predictionResponse("SC-RETRY"),
			maxAttempts:  3,
			wantAttempts: 2,
			wantRetries:  1,
			wantSuccess:  1,
		},
		{
			name:         "retry exhaustion",
			statuses:     []int{http.StatusTooManyRequests, http.StatusServiceUnavailable},
			maxAttempts:  2,
			wantAttempts: 2,
			wantRetries:  1,
			wantFailures: 1,
		},
		{
			name:         "permanent client error",
			statuses:     []int{http.StatusBadRequest},
			maxAttempts:  3,
			wantAttempts: 1,
			wantFailures: 1,
		},
		{
			name:         "malformed response",
			statuses:     []int{http.StatusOK},
			response:     `{"vehicle_id":`,
			maxAttempts:  3,
			wantAttempts: 1,
			wantFailures: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var requestCount int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				index := int(atomic.AddInt32(&requestCount, 1)) - 1
				if index >= len(test.statuses) {
					index = len(test.statuses) - 1
				}
				status := test.statuses[index]
				w.WriteHeader(status)
				if status == http.StatusOK {
					response := test.response
					if response == "" {
						response = predictionResponse("SC-RETRY")
					}
					_, _ = w.Write([]byte(response))
				}
			}))
			defer server.Close()

			history := NewModelHistoryManager()
			now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
			addInferenceHistory(t, history, "SC-RETRY", 97, now, now)
			config := inferenceTestConfig(server.URL + "/predict")
			config.MaxAttempts = test.maxAttempts
			scheduler := startInferenceTestScheduler(t, config, history, nil)
			scheduler.Schedule("SC-RETRY")
			metrics := waitForInferenceMetric(t, scheduler, func(m InferenceMetrics) bool {
				return m.Successful+m.Failed == 1
			})
			if metrics.Attempts != test.wantAttempts ||
				metrics.Retries != test.wantRetries ||
				metrics.Successful != test.wantSuccess ||
				metrics.Failed != test.wantFailures {
				t.Fatalf("metrics = %+v", metrics)
			}
		})
	}
}

func TestInferenceTimeoutAndConnectionFailureAreRecorded(t *testing.T) {
	tests := []struct {
		name    string
		setup   func() (string, func())
		timeout time.Duration
	}{
		{
			name: "timeout",
			setup: func() (string, func()) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(100 * time.Millisecond)
				}))
				return server.URL + "/predict", server.Close
			},
			timeout: 15 * time.Millisecond,
		},
		{
			name: "connection failure",
			setup: func() (string, func()) {
				server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				endpoint := server.URL + "/predict"
				server.Close()
				return endpoint, func() {}
			},
			timeout: time.Second,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			endpoint, cleanup := test.setup()
			defer cleanup()
			history := NewModelHistoryManager()
			now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
			addInferenceHistory(t, history, "SC-FAIL", 97, now, now)
			config := inferenceTestConfig(endpoint)
			config.RequestTimeout = test.timeout
			config.MaxAttempts = 1
			scheduler := startInferenceTestScheduler(t, config, history, nil)
			scheduler.Schedule("SC-FAIL")
			metrics := waitForInferenceMetric(t, scheduler, func(m InferenceMetrics) bool {
				return m.Failed == 1
			})
			if metrics.Attempts != 1 {
				t.Fatalf("attempts = %d, want 1", metrics.Attempts)
			}
		})
	}
}

func TestInferenceShutdownCancelsRequestAndRetryBackoff(t *testing.T) {
	t.Run("in flight request", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		}))
		defer server.Close()
		history := NewModelHistoryManager()
		now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		addInferenceHistory(t, history, "SC-CANCEL", 97, now, now)
		config := inferenceTestConfig(server.URL + "/predict")
		config.RequestTimeout = time.Minute
		scheduler := startInferenceTestScheduler(
			t,
			config,
			history,
			nil,
		)
		scheduler.Schedule("SC-CANCEL")
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("request did not start")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := scheduler.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		close(release)
		metrics := scheduler.Metrics()
		if metrics.ActiveWorkers != 0 || metrics.Failed != 1 {
			t.Fatalf("shutdown metrics = %+v, want no active workers and one cancelled request", metrics)
		}
		if got := scheduler.Schedule("SC-CANCEL"); got != InferenceRejected {
			t.Fatalf("schedule after shutdown = %q, want rejected", got)
		}
	})

	t.Run("retry backoff", func(t *testing.T) {
		var requestCount int32
		firstAttempt := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&requestCount, 1)
			close(firstAttempt)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()
		history := NewModelHistoryManager()
		now := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		addInferenceHistory(t, history, "SC-BACKOFF", 97, now, now)
		config := inferenceTestConfig(server.URL + "/predict")
		config.InitialBackoff = time.Second
		config.MaxBackoff = time.Second
		scheduler := startInferenceTestScheduler(t, config, history, nil)
		scheduler.Schedule("SC-BACKOFF")
		select {
		case <-firstAttempt:
		case <-time.After(time.Second):
			t.Fatal("first retry attempt did not start")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := scheduler.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := atomic.LoadInt32(&requestCount); got != 1 {
			t.Fatalf("requests after cancelling backoff = %d, want 1", got)
		}
	})
}

func TestInferenceSnapshotRetainsAnchorAndAllReadings(t *testing.T) {
	type requestSummary struct {
		count          int
		firstTimestamp time.Time
	}
	requests := make(chan requestSummary, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Readings []struct {
				Timestamp time.Time `json:"Timestamp"`
			} `json:"readings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requests <- requestSummary{
			count:          len(payload.Readings),
			firstTimestamp: payload.Readings[0].Timestamp,
		}
		_, _ = w.Write([]byte(predictionResponse("SC-ANCHOR")))
	}))
	defer server.Close()
	history := NewModelHistoryManager()
	modelStart := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	eventStart := modelStart.Add(-10 * 24 * time.Hour)
	addInferenceHistory(t, history, "SC-ANCHOR", 120, modelStart, eventStart)
	results := make(chan PredictionResult, 1)
	scheduler := startInferenceTestScheduler(
		t,
		inferenceTestConfig(server.URL+"/predict"),
		history,
		results,
	)
	scheduler.Schedule("SC-ANCHOR")
	waitForInferenceResults(t, results, 1)
	summary := <-requests
	if summary.count != 120 {
		t.Fatalf("request readings = %d, want all 120", summary.count)
	}
	if !summary.firstTimestamp.Equal(modelStart) {
		t.Fatalf("first API Timestamp = %s, want lifecycle anchor model time %s", summary.firstTimestamp, modelStart)
	}
	if !history.Readings("SC-ANCHOR")[0].ModelTimestamp.Equal(modelStart) {
		t.Fatal("inference changed the lifecycle anchor")
	}
}

func TestInferenceResponseRejectsMissingAndInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "missing fields", body: `{"vehicle_id":"SC-1"}`},
		{name: "invalid failure probability", body: strings.Replace(predictionResponse("SC-1"), `"failure_probability":0.72`, `"failure_probability":1.2`, 1)},
		{name: "wrong vehicle", body: predictionResponse("SC-OTHER")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := decodePredictionResponse([]byte(test.body), "SC-1"); err == nil {
				t.Fatal("invalid prediction response was accepted")
			}
		})
	}
}
