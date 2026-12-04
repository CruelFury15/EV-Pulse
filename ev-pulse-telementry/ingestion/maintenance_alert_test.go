package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type maintenanceAlertWriteOutcome struct {
	written bool
	err     error
}

type scriptedMaintenanceAlertWriter struct {
	mu          sync.Mutex
	outcomes    []maintenanceAlertWriteOutcome
	transitions []MaintenanceAlertTransition
	entered     chan struct{}
	release     chan struct{}
	enteredOne  sync.Once
}

func (w *scriptedMaintenanceAlertWriter) WriteMaintenanceAlert(
	ctx context.Context,
	transition MaintenanceAlertTransition,
) (bool, error) {
	w.mu.Lock()
	w.transitions = append(w.transitions, transition)
	index := len(w.transitions) - 1
	outcome := maintenanceAlertWriteOutcome{written: true}
	if index < len(w.outcomes) {
		outcome = w.outcomes[index]
	}
	entered := w.entered
	release := w.release
	w.mu.Unlock()

	if entered != nil {
		w.enteredOne.Do(func() { close(entered) })
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return outcome.written, outcome.err
}

func (w *scriptedMaintenanceAlertWriter) Calls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.transitions)
}

func newMaintenanceAlertTestEngine(
	t *testing.T,
	writer MaintenanceAlertWriter,
) *MaintenanceAlertEngine {
	t.Helper()
	engine, err := NewMaintenanceAlertEngine(
		defaultMaintenanceAlertConfig(),
		NewMaintenanceAlertPersister(writer),
	)
	if err != nil {
		t.Fatalf("NewMaintenanceAlertEngine: %v", err)
	}
	return engine
}

func maintenanceAlertTestPrediction(
	vehicleID string,
	step int,
	probability float64,
	critical bool,
) PredictionResult {
	return PredictionResult{
		ScooterID:            vehicleID,
		VehicleID:            vehicleID,
		ModelTimestamp:       time.Date(2028, 6, 7, 8, 0, 0, 0, time.UTC).Add(time.Duration(step) * 15 * time.Minute),
		TelemetryTimestamp:   time.Date(2026, 12, 2, 8, 59, 0, 0, time.UTC).Add(time.Duration(step) * time.Minute),
		InferenceCompletedAt: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC).Add(time.Duration(step) * time.Minute),
		RULPredictedHours:    72.5,
		RULConservativeHours: 60,
		FailureProbability:   probability,
		IsCritical:           critical,
		ThresholdsUsed: PredictionThresholds{
			CriticalRULHours: 24,
			Classifier:       0.6,
			SafetyMargin:     12,
		},
	}
}

func evaluateAlert(
	t *testing.T,
	engine *MaintenanceAlertEngine,
	result PredictionResult,
) (*MaintenanceAlertTransition, bool) {
	t.Helper()
	transition, written, err := engine.EvaluateAndPersist(context.Background(), result)
	if err != nil {
		t.Fatalf("EvaluateAndPersist: %v", err)
	}
	return transition, written
}

func TestMaintenanceAlertConfigValidationAndEnvironment(t *testing.T) {
	if got := defaultMaintenanceAlertConfig(); got.WarningProbabilityThreshold != 0.6 ||
		got.RecoveryProbabilityThreshold != 0.4 {
		t.Fatalf("default config = %+v, want warning 0.6 and recovery 0.4", got)
	}

	tests := []struct {
		name   string
		config MaintenanceAlertConfig
	}{
		{"warning below zero", MaintenanceAlertConfig{-0.1, 0}},
		{"warning above one", MaintenanceAlertConfig{1.1, 0}},
		{"recovery below zero", MaintenanceAlertConfig{0.6, -0.1}},
		{"recovery above one", MaintenanceAlertConfig{1, 1.1}},
		{"equal thresholds", MaintenanceAlertConfig{0.5, 0.5}},
		{"recovery above warning", MaintenanceAlertConfig{0.4, 0.5}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.config.validate(); err == nil {
				t.Fatal("validate succeeded for invalid thresholds")
			}
		})
	}

	t.Setenv("XMODEL_WARNING_PROBABILITY_THRESHOLD", "0.75")
	t.Setenv("XMODEL_RECOVERY_PROBABILITY_THRESHOLD", "0.25")
	config, err := maintenanceAlertConfigFromEnv()
	if err != nil {
		t.Fatalf("maintenanceAlertConfigFromEnv: %v", err)
	}
	if config.WarningProbabilityThreshold != 0.75 ||
		config.RecoveryProbabilityThreshold != 0.25 {
		t.Fatalf("environment config = %+v", config)
	}

	t.Setenv("XMODEL_WARNING_PROBABILITY_THRESHOLD", "NaN")
	if _, err := maintenanceAlertConfigFromEnv(); err == nil {
		t.Fatal("non-finite environment threshold was accepted")
	}
}

func TestMaintenanceAlertLifecycleTransitionsAndEpisodes(t *testing.T) {
	writer := &scriptedMaintenanceAlertWriter{}
	engine := newMaintenanceAlertTestEngine(t, writer)

	if transition, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-A", 0, 0.2, false),
	); transition != nil || written {
		t.Fatalf("NORMAL no-concern evaluation = %+v, %t; want no transition", transition, written)
	}

	firstWarning, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-A", 1, 0.6, false),
	)
	if !written || firstWarning == nil ||
		firstWarning.PreviousState != MaintenanceAlertNormal ||
		firstWarning.CurrentState != MaintenanceAlertWarning {
		t.Fatalf("NORMAL to WARNING transition = %+v, %t", firstWarning, written)
	}
	firstAlertID := firstWarning.AlertID
	firstCreatedAt := firstWarning.TransitionTimestamp

	escalated, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-A", 2, 0.1, true),
	)
	if !written || escalated == nil ||
		escalated.PreviousState != MaintenanceAlertWarning ||
		escalated.CurrentState != MaintenanceAlertCritical ||
		escalated.AlertID != firstAlertID {
		t.Fatalf("WARNING to CRITICAL transition = %+v, %t", escalated, written)
	}

	downgraded, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-A", 3, 0.6, false),
	)
	if !written || downgraded == nil ||
		downgraded.PreviousState != MaintenanceAlertCritical ||
		downgraded.CurrentState != MaintenanceAlertWarning ||
		downgraded.AlertID != firstAlertID {
		t.Fatalf("CRITICAL to WARNING transition = %+v, %t", downgraded, written)
	}

	recovered, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-A", 4, 0.4, false),
	)
	if !written || recovered == nil ||
		recovered.PreviousState != MaintenanceAlertWarning ||
		recovered.CurrentState != MaintenanceAlertRecovered ||
		recovered.AlertID != firstAlertID {
		t.Fatalf("WARNING to RECOVERED transition = %+v, %t", recovered, written)
	}

	normal, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-A", 5, 0.2, false),
	)
	if !written || normal == nil ||
		normal.PreviousState != MaintenanceAlertRecovered ||
		normal.CurrentState != MaintenanceAlertNormal ||
		normal.AlertID != firstAlertID {
		t.Fatalf("RECOVERED to NORMAL transition = %+v, %t", normal, written)
	}

	secondWarning, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-A", 6, 0.8, false),
	)
	if !written || secondWarning == nil ||
		secondWarning.CurrentState != MaintenanceAlertWarning ||
		secondWarning.AlertID == firstAlertID {
		t.Fatalf("new alert episode = %+v, %t", secondWarning, written)
	}

	snapshot, ok := engine.Snapshot("SC-A")
	if !ok || snapshot.CurrentState != MaintenanceAlertWarning ||
		snapshot.AlertID != secondWarning.AlertID ||
		!snapshot.CreatedAt.Equal(secondWarning.TransitionTimestamp) ||
		len(snapshot.History) != 6 {
		t.Fatalf("final snapshot = %+v, exists=%t", snapshot, ok)
	}
	if !firstCreatedAt.Equal(firstWarning.TransitionTimestamp) {
		t.Fatal("first episode creation time changed")
	}

	criticalEngine := newMaintenanceAlertTestEngine(t, &scriptedMaintenanceAlertWriter{})
	critical, written := evaluateAlert(
		t,
		criticalEngine,
		maintenanceAlertTestPrediction("SC-CRITICAL", 0, 0.01, true),
	)
	if !written || critical == nil ||
		critical.PreviousState != MaintenanceAlertNormal ||
		critical.CurrentState != MaintenanceAlertCritical {
		t.Fatalf("NORMAL to CRITICAL transition = %+v, %t", critical, written)
	}
	recoveredCritical, written := evaluateAlert(
		t,
		criticalEngine,
		maintenanceAlertTestPrediction("SC-CRITICAL", 1, 0.3, false),
	)
	if !written || recoveredCritical == nil ||
		recoveredCritical.PreviousState != MaintenanceAlertCritical ||
		recoveredCritical.CurrentState != MaintenanceAlertRecovered {
		t.Fatalf("CRITICAL to RECOVERED transition = %+v, %t", recoveredCritical, written)
	}
}

func TestMaintenanceAlertRecoveryHysteresis(t *testing.T) {
	writer := &scriptedMaintenanceAlertWriter{}
	engine := newMaintenanceAlertTestEngine(t, writer)
	first, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-HYSTERESIS", 0, 0.7, false),
	)
	if !written || first == nil {
		t.Fatal("expected initial WARNING transition")
	}

	for step, probability := range []float64{0.5, 0.41} {
		transition, written := evaluateAlert(
			t,
			engine,
			maintenanceAlertTestPrediction("SC-HYSTERESIS", step+1, probability, false),
		)
		if transition != nil || written {
			t.Fatalf("probability %.2f should preserve WARNING without transition", probability)
		}
	}
	recovered, written := evaluateAlert(
		t,
		engine,
		maintenanceAlertTestPrediction("SC-HYSTERESIS", 3, 0.4, false),
	)
	if !written || recovered == nil ||
		recovered.CurrentState != MaintenanceAlertRecovered {
		t.Fatalf("recovery threshold transition = %+v, %t", recovered, written)
	}
}

func TestMaintenanceAlertDuplicatesOutOfOrderAndVehicleIsolation(t *testing.T) {
	writer := &scriptedMaintenanceAlertWriter{}
	engine := newMaintenanceAlertTestEngine(t, writer)
	firstResult := maintenanceAlertTestPrediction("SC-A", 4, 0.7, false)
	first, written := evaluateAlert(t, engine, firstResult)
	if !written || first == nil {
		t.Fatal("expected first alert transition")
	}

	duplicate := firstResult
	duplicate.IsCritical = true
	duplicate.FailureProbability = 0.99
	if transition, written := evaluateAlert(t, engine, duplicate); transition != nil || written {
		t.Fatalf("duplicate prediction produced a transition: %+v, %t", transition, written)
	}
	older := maintenanceAlertTestPrediction("SC-A", 3, 0.1, false)
	if transition, written := evaluateAlert(t, engine, older); transition != nil || written {
		t.Fatalf("older prediction produced a transition: %+v, %t", transition, written)
	}

	otherVehicle := maintenanceAlertTestPrediction("SC-B", 0, 0.2, false)
	if transition, written := evaluateAlert(t, engine, otherVehicle); transition != nil || written {
		t.Fatalf("independent NORMAL vehicle produced a transition: %+v, %t", transition, written)
	}
	otherState, ok := engine.Snapshot("SC-B")
	if !ok || otherState.CurrentState != MaintenanceAlertNormal ||
		otherState.LastModelTimestamp.IsZero() {
		t.Fatalf("independent vehicle state = %+v, exists=%t", otherState, ok)
	}
	current, ok := engine.Snapshot("SC-A")
	if !ok || current.CurrentState != MaintenanceAlertWarning ||
		!current.LastModelTimestamp.Equal(firstResult.ModelTimestamp) ||
		len(current.History) != 1 || writer.Calls() != 1 {
		t.Fatalf("duplicate/out-of-order evaluation changed state: %+v, calls=%d", current, writer.Calls())
	}
}

func TestStaleOrUnavailablePredictionCannotRecoverAlert(t *testing.T) {
	history := NewModelHistoryManager()
	writer := &scriptedMaintenanceAlertWriter{}
	engine, err := NewMaintenanceAlertEngine(
		defaultMaintenanceAlertConfig(),
		NewMaintenanceAlertPersister(writer),
		history,
	)
	if err != nil {
		t.Fatalf("NewMaintenanceAlertEngine: %v", err)
	}
	warning := maintenanceAlertTestPrediction("SC-STALE", 5, 0.7, false)
	if !history.Add(modelHistoryReading(
		warning.VehicleID,
		warning.ModelTimestamp,
		warning.InferenceCompletedAt,
	)) {
		t.Fatal("failed to add current warning reading")
	}
	transition, written := evaluateAlert(t, engine, warning)
	if !written || transition == nil {
		t.Fatal("expected initial WARNING transition")
	}

	newer := maintenanceAlertTestPrediction("SC-STALE", 7, 0.7, false)
	if !history.Add(modelHistoryReading(
		newer.VehicleID,
		newer.ModelTimestamp,
		newer.InferenceCompletedAt,
	)) {
		t.Fatal("failed to add newer reading")
	}
	stale := maintenanceAlertTestPrediction("SC-STALE", 6, 0.1, false)
	if staleTransition, written := evaluateAlert(t, engine, stale); staleTransition != nil || written {
		t.Fatalf("stale prediction recovered alert: %+v, %t", staleTransition, written)
	}
	if _, _, err := engine.EvaluateAndPersist(context.Background(), PredictionResult{}); err == nil {
		t.Fatal("unavailable/invalid prediction was accepted")
	}
	snapshot, _ := engine.Snapshot("SC-STALE")
	if snapshot.CurrentState != MaintenanceAlertWarning ||
		!snapshot.LastModelTimestamp.Equal(warning.ModelTimestamp) ||
		len(snapshot.History) != 1 || writer.Calls() != 1 {
		t.Fatalf("invalid prediction changed active alert: %+v", snapshot)
	}
}

func TestMaintenanceAlertPersistenceRetryAndMetrics(t *testing.T) {
	expected := testMaintenanceAlertTransition()
	writer := &scriptedMaintenanceAlertWriter{
		outcomes: []maintenanceAlertWriteOutcome{
			{err: errors.New("temporary failure")},
			{written: true},
		},
	}
	persister := NewMaintenanceAlertPersister(writer)
	written, err := persister.Persist(context.Background(), expected)
	if err != nil || !written {
		t.Fatalf("Persist = %t, %v; want persisted", written, err)
	}
	if writer.Calls() != 2 {
		t.Fatalf("writer calls = %d, want bounded retry after one failure", writer.Calls())
	}
	metrics := persister.Metrics()
	if metrics.Attempts != 2 || metrics.Succeeded != 1 ||
		metrics.Failed != 0 || metrics.Duplicates != 0 {
		t.Fatalf("persistence metrics = %+v", metrics)
	}

	failedWriter := &scriptedMaintenanceAlertWriter{
		outcomes: []maintenanceAlertWriteOutcome{
			{err: errors.New("write 1")},
			{err: errors.New("write 2")},
			{err: errors.New("write 3")},
		},
	}
	failedPersister := NewMaintenanceAlertPersister(failedWriter)
	if written, err := failedPersister.Persist(context.Background(), expected); written || err == nil {
		t.Fatalf("permanent failure = %t, %v; want error", written, err)
	}
	if failedWriter.Calls() != maintenanceAlertMaxWriteAttempts {
		t.Fatalf("permanent failure attempts = %d", failedWriter.Calls())
	}
	if got := failedPersister.Metrics(); got.Failed != 1 || got.Attempts != 3 {
		t.Fatalf("failure metrics = %+v", got)
	}
}

func TestIsMissingMaintenanceAlertTable(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       bool
	}{
		{
			name:       "missing maintenance alert table",
			statusCode: http.StatusBadRequest,
			body:       "table 'public.iox.xmodel_maintenance_alerts' not found",
			want:       true,
		},
		{
			name:       "unrelated SQL error",
			statusCode: http.StatusBadRequest,
			body:       "invalid SQL syntax",
			want:       false,
		},
		{
			name:       "authentication failure",
			statusCode: http.StatusUnauthorized,
			body:       "xmodel_maintenance_alerts not found",
			want:       false,
		},
		{
			name:       "different missing table",
			statusCode: http.StatusBadRequest,
			body:       "table 'other_table' not found",
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isMissingMaintenanceAlertTable(
				tt.statusCode,
				[]byte(tt.body),
			)

			if got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMaintenanceAlertLineProtocolAndIdentity(t *testing.T) {
	transition := testMaintenanceAlertTransition()
	transition.VehicleID = `EV,= 01\`
	line, err := maintenanceAlertLineProtocol(transition)
	if err != nil {
		t.Fatalf("maintenanceAlertLineProtocol: %v", err)
	}
	if !strings.HasPrefix(
		line,
		`xmodel_maintenance_alerts,vehicle_id=EV\,\=\ 01\\,alert_id=`,
	) {
		t.Fatalf("measurement or escaped tags are incorrect: %s", line)
	}
	fields := []string{
		`previous_state="NORMAL"`,
		`current_state="WARNING"`,
		"failure_probability=0.7",
		"rul_predicted_hours=72.5",
		"rul_conservative_hours=60",
		`model_timestamp="2028-06-07T08:15:00Z"`,
		`inference_completed_at="2026-12-02T09:01:00Z"`,
		`transition_timestamp="2026-12-02T09:01:00Z"`,
	}
	for _, field := range fields {
		if !strings.Contains(line, field) {
			t.Errorf("line protocol missing %q: %s", field, line)
		}
	}
	if !strings.HasSuffix(
		line,
		fmt.Sprintf(" %d", transition.ModelTimestamp.UnixNano()),
	) {
		t.Fatalf("point timestamp does not use ModelTimestamp: %s", line)
	}
	query := maintenanceAlertExistsQuery(transition)
	if !strings.Contains(query, "alert_id") ||
		!strings.Contains(query, "time = TIMESTAMP") ||
		!strings.Contains(query, transition.ModelTimestamp.UTC().Format(time.RFC3339Nano)) {
		t.Fatalf("idempotency query omits point identity fields: %s", query)
	}

	otherModelTime := transition
	otherModelTime.ModelTimestamp = otherModelTime.ModelTimestamp.Add(15 * time.Minute)
	if maintenanceAlertExistsQuery(otherModelTime) == query {
		t.Fatal("different model timestamps share the same transition identity")
	}
}

func TestInfluxMaintenanceAlertWriterDeduplicatesTransition(t *testing.T) {
	transition := testMaintenanceAlertTransition()
	stored := make(map[string]bool)
	var writes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/query_sql":
			query := r.URL.Query().Get("q")
			if query != maintenanceAlertExistsQuery(transition) {
				t.Errorf("idempotency query = %q", query)
			}
			if stored[query] {
				_, _ = fmt.Fprintf(w, `{"vehicle_id":%q}`+"\n", transition.VehicleID)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/write_lp":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read line protocol: %v", err)
			}
			if !strings.Contains(string(body), maintenanceAlertMeasurement) {
				t.Errorf("write body = %q", body)
			}
			if r.Header.Get("Authorization") != "Bearer token" {
				t.Errorf("authorization header = %q", r.Header.Get("Authorization"))
			}
			stored[maintenanceAlertExistsQuery(transition)] = true
			writes++
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	endpoint, err := influxWriteEndpoint(server.URL, "db")
	if err != nil {
		t.Fatalf("influxWriteEndpoint: %v", err)
	}
	writer := NewInfluxMaintenanceAlertWriter(server.Client(), endpoint, "token")
	first, err := writer.WriteMaintenanceAlert(context.Background(), transition)
	if err != nil || !first {
		t.Fatalf("first write = %t, %v", first, err)
	}
	second, err := writer.WriteMaintenanceAlert(context.Background(), transition)
	if err != nil || second {
		t.Fatalf("duplicate write = %t, %v; want skipped", second, err)
	}
	if writes != 1 {
		t.Fatalf("Influx write requests = %d, want 1", writes)
	}
}

func TestMaintenanceAlertRestoreLoadsOrderedHistory(t *testing.T) {
	transitions := []MaintenanceAlertTransition{
		testMaintenanceAlertTransition(),
	}
	transitions[0].VehicleID = "SC-RESTORE"
	transitions[0].ModelTimestamp = time.Date(2028, 6, 7, 8, 0, 0, 0, time.UTC)
	transitions[0].InferenceCompletedAt = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	transitions[0].TransitionTimestamp = transitions[0].InferenceCompletedAt

	recovered := transitions[0]
	recovered.PreviousState = MaintenanceAlertWarning
	recovered.CurrentState = MaintenanceAlertRecovered
	recovered.ModelTimestamp = transitions[0].ModelTimestamp.Add(15 * time.Minute)
	recovered.InferenceCompletedAt = transitions[0].InferenceCompletedAt.Add(time.Minute)
	recovered.TransitionTimestamp = recovered.InferenceCompletedAt

	normal := recovered
	normal.PreviousState = MaintenanceAlertRecovered
	normal.CurrentState = MaintenanceAlertNormal
	normal.ModelTimestamp = recovered.ModelTimestamp.Add(15 * time.Minute)
	normal.InferenceCompletedAt = recovered.InferenceCompletedAt.Add(time.Minute)
	normal.TransitionTimestamp = normal.InferenceCompletedAt

	rows := []MaintenanceAlertTransition{normal, recovered, transitions[0]}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v3/query_sql" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("missing query authorization")
		}
		query := r.URL.Query().Get("q")
		if !strings.Contains(query, "FROM xmodel_maintenance_alerts") {
			t.Errorf("history query = %q", query)
		}
		encoder := json.NewEncoder(w)
		for _, transition := range rows {
			row := map[string]interface{}{
				"vehicle_id":             transition.VehicleID,
				"alert_id":               transition.AlertID,
				"previous_state":         transition.PreviousState,
				"current_state":          transition.CurrentState,
				"failure_probability":    transition.FailureProbability,
				"rul_predicted_hours":    transition.RULPredictedHours,
				"rul_conservative_hours": transition.RULConservativeHours,
				"model_timestamp":        transition.ModelTimestamp.Format(time.RFC3339Nano),
				"inference_completed_at": transition.InferenceCompletedAt.Format(time.RFC3339Nano),
				"transition_timestamp":   transition.TransitionTimestamp.Format(time.RFC3339Nano),
			}
			if err := encoder.Encode(row); err != nil {
				t.Errorf("encode restored row: %v", err)
			}
		}
	}))
	defer server.Close()

	endpoint, err := influxWriteEndpoint(server.URL, "db")
	if err != nil {
		t.Fatalf("influxWriteEndpoint: %v", err)
	}
	loaded, err := loadMaintenanceAlertHistory(
		context.Background(),
		server.Client(),
		endpoint,
		"token",
	)
	if err != nil {
		t.Fatalf("loadMaintenanceAlertHistory: %v", err)
	}
	if len(loaded) != 3 ||
		!loaded[0].ModelTimestamp.Before(loaded[1].ModelTimestamp) ||
		!loaded[1].ModelTimestamp.Before(loaded[2].ModelTimestamp) {
		t.Fatalf("loaded transitions not ordered by model time: %+v", loaded)
	}

	engine := newMaintenanceAlertTestEngine(t, &scriptedMaintenanceAlertWriter{})
	if err := engine.Restore(loaded); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	snapshot, ok := engine.Snapshot("SC-RESTORE")
	if !ok || snapshot.CurrentState != MaintenanceAlertNormal ||
		snapshot.AlertID != transitions[0].AlertID ||
		!snapshot.CreatedAt.Equal(transitions[0].TransitionTimestamp) ||
		len(snapshot.History) != 3 ||
		!snapshot.LastModelTimestamp.Equal(normal.ModelTimestamp) {
		t.Fatalf("restored snapshot = %+v, exists=%t", snapshot, ok)
	}
}

func addMaintenanceAlertTestClient(hub *Hub, buffer int) *Client {
	client := &Client{
		send:                 make(chan Telemetry, buffer),
		predictionSend:       make(chan PredictionEvent, buffer),
		maintenanceAlertSend: make(chan MaintenanceAlertEvent, buffer),
		done:                 make(chan struct{}),
	}
	hub.mu.Lock()
	hub.clients[client] = struct{}{}
	hub.mu.Unlock()
	return client
}

func TestMaintenanceAlertPersistenceControlsBroadcast(t *testing.T) {
	result := maintenanceAlertTestPrediction("SC-BROADCAST", 0, 0.7, false)
	alertWriter := &scriptedMaintenanceAlertWriter{}
	engine := newMaintenanceAlertTestEngine(t, alertWriter)
	hub := NewHub()
	client := addMaintenanceAlertTestClient(hub, 4)
	predictionWriter := &scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{{written: true}, {written: false}},
	}
	predictionPersister := NewPredictionPersister(predictionWriter)

	predictionWritten, alertWritten, slowPrediction, slowAlert, predictionErr, alertErr :=
		persistPredictionAndMaintenanceAlert(
			context.Background(),
			predictionPersister,
			engine,
			hub,
			result,
		)
	if predictionErr != nil || alertErr != nil ||
		!predictionWritten || !alertWritten ||
		slowPrediction != 0 || slowAlert != 0 {
		t.Fatalf(
			"persist/broadcast outcome = prediction %t alert %t slow %d/%d errors %v/%v",
			predictionWritten, alertWritten, slowPrediction, slowAlert, predictionErr, alertErr,
		)
	}
	if len(client.predictionSend) != 1 || len(client.maintenanceAlertSend) != 1 {
		t.Fatalf(
			"queued events prediction=%d alert=%d; want one each",
			len(client.predictionSend),
			len(client.maintenanceAlertSend),
		)
	}
	predictionEvent := <-client.predictionSend
	if predictionEvent.EventType != PredictionEventType ||
		predictionEvent.VehicleID != result.VehicleID ||
		predictionEvent.TelemetryTimestamp == nil ||
		!predictionEvent.TelemetryTimestamp.Equal(result.TelemetryTimestamp) {
		t.Fatalf("prediction event does not match persisted result: %+v", predictionEvent)
	}
	event := <-client.maintenanceAlertSend
	if event.EventType != MaintenanceAlertEventType ||
		event.SchemaVersion != MaintenanceAlertEventSchemaVersion ||
		event.VehicleID != result.VehicleID ||
		event.AlertID == "" ||
		event.PreviousState != MaintenanceAlertNormal ||
		event.CurrentState != MaintenanceAlertWarning ||
		event.FailureProbability != result.FailureProbability ||
		event.RULPredictedHours != result.RULPredictedHours ||
		event.RULConservativeHours != result.RULConservativeHours ||
		!event.ModelTimestamp.Equal(result.ModelTimestamp) ||
		event.TelemetryTimestamp == nil ||
		!event.TelemetryTimestamp.Equal(result.TelemetryTimestamp) ||
		!event.InferenceCompletedAt.Equal(result.InferenceCompletedAt) ||
		!event.TransitionTimestamp.Equal(result.InferenceCompletedAt) {
		t.Fatalf("maintenance alert event does not match persisted transition: %+v", event)
	}

	predictionWritten, alertWritten, _, _, predictionErr, alertErr =
		persistPredictionAndMaintenanceAlert(
			context.Background(),
			predictionPersister,
			engine,
			hub,
			result,
		)
	if predictionErr != nil || alertErr != nil || predictionWritten || alertWritten {
		t.Fatalf(
			"duplicate result = prediction %t alert %t errors %v/%v",
			predictionWritten, alertWritten, predictionErr, alertErr,
		)
	}
	if len(client.predictionSend) != 0 || len(client.maintenanceAlertSend) != 0 {
		t.Fatalf(
			"duplicate result broadcast events prediction=%d alert=%d",
			len(client.predictionSend),
			len(client.maintenanceAlertSend),
		)
	}
	if alertWriter.Calls() != 1 {
		t.Fatalf("duplicate result wrote alert transitions %d times", alertWriter.Calls())
	}
}

func TestMaintenanceAlertPersistenceFailureAndDuplicateDoNotBroadcast(t *testing.T) {
	result := maintenanceAlertTestPrediction("SC-ALERT-FAIL", 0, 0.7, false)
	hub := NewHub()
	client := addMaintenanceAlertTestClient(hub, 8)
	predictionPersister := NewPredictionPersister(&scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{{written: true}},
	})
	failedWriter := &scriptedMaintenanceAlertWriter{
		outcomes: []maintenanceAlertWriteOutcome{
			{err: errors.New("write failed 1")},
			{err: errors.New("write failed 2")},
			{err: errors.New("write failed 3")},
		},
	}
	engine := newMaintenanceAlertTestEngine(t, failedWriter)
	_, alertWritten, _, _, predictionErr, alertErr := persistPredictionAndMaintenanceAlert(
		context.Background(),
		predictionPersister,
		engine,
		hub,
		result,
	)
	if predictionErr != nil || alertErr == nil || alertWritten {
		t.Fatalf("failure result alert=%t errors=%v/%v", alertWritten, predictionErr, alertErr)
	}
	if len(client.maintenanceAlertSend) != 0 || len(client.predictionSend) != 1 {
		t.Fatalf(
			"failed alert persistence broadcast prediction=%d alert=%d",
			len(client.predictionSend),
			len(client.maintenanceAlertSend),
		)
	}
	if metrics := engine.persister.Metrics(); metrics.Failed != 1 ||
		metrics.Attempts != maintenanceAlertMaxWriteAttempts {
		t.Fatalf("alert persistence failure metrics = %+v", metrics)
	}

	duplicateHub := NewHub()
	duplicateClient := addMaintenanceAlertTestClient(duplicateHub, 4)
	duplicatePredictionPersister := NewPredictionPersister(&scriptedPredictionWriter{
		outcomes: []predictionWriteOutcome{{written: true}},
	})
	duplicateEngine := newMaintenanceAlertTestEngine(
		t,
		&scriptedMaintenanceAlertWriter{
			outcomes: []maintenanceAlertWriteOutcome{{written: false}},
		},
	)
	_, alertWritten, _, _, predictionErr, alertErr = persistPredictionAndMaintenanceAlert(
		context.Background(),
		duplicatePredictionPersister,
		duplicateEngine,
		duplicateHub,
		result,
	)
	if predictionErr != nil || alertErr != nil || alertWritten {
		t.Fatalf("duplicate alert persistence = %t, errors=%v/%v", alertWritten, predictionErr, alertErr)
	}
	if len(duplicateClient.maintenanceAlertSend) != 0 {
		t.Fatalf("duplicate persisted transition broadcast %d events", len(duplicateClient.maintenanceAlertSend))
	}
}

func TestConcurrentMaintenanceAlertEvaluationsPersistOnce(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	writer := &scriptedMaintenanceAlertWriter{
		entered: entered,
		release: release,
	}
	engine := newMaintenanceAlertTestEngine(t, writer)
	result := maintenanceAlertTestPrediction("SC-CONCURRENT", 1, 0.8, false)

	const evaluations = 32
	start := make(chan struct{})
	ready := make(chan struct{}, evaluations)
	errs := make(chan error, evaluations)
	var workers sync.WaitGroup
	for i := 0; i < evaluations; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			ready <- struct{}{}
			<-start
			_, _, err := engine.EvaluateAndPersist(context.Background(), result)
			errs <- err
		}()
	}
	for i := 0; i < evaluations; i++ {
		<-ready
	}
	close(start)
	<-entered
	close(release)
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent evaluation: %v", err)
		}
	}
	if writer.Calls() != 1 {
		t.Fatalf("concurrent writer calls = %d, want exactly one", writer.Calls())
	}
	snapshot, _ := engine.Snapshot(result.VehicleID)
	if len(snapshot.History) != 1 ||
		snapshot.CurrentState != MaintenanceAlertWarning {
		t.Fatalf("concurrent state = %+v", snapshot)
	}
}

func testMaintenanceAlertTransition() MaintenanceAlertTransition {
	result := maintenanceAlertTestPrediction("SC-ALERT", 1, 0.7, false)
	return MaintenanceAlertTransition{
		VehicleID:            result.VehicleID,
		AlertID:              deterministicMaintenanceAlertID(result.VehicleID, result.ModelTimestamp),
		PreviousState:        MaintenanceAlertNormal,
		CurrentState:         MaintenanceAlertWarning,
		FailureProbability:   result.FailureProbability,
		RULPredictedHours:    result.RULPredictedHours,
		RULConservativeHours: result.RULConservativeHours,
		ModelTimestamp:       result.ModelTimestamp,
		InferenceCompletedAt: result.InferenceCompletedAt,
		TransitionTimestamp:  result.InferenceCompletedAt,
	}
}

func TestMaintenanceAlertEventTelemetryTimestampIsOptional(t *testing.T) {
	transition := testMaintenanceAlertTransition()
	transition.TelemetryTimestamp = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	payload, err := json.Marshal(newMaintenanceAlertEvent(transition))
	if err != nil {
		t.Fatalf("marshal maintenance alert event: %v", err)
	}
	if !strings.Contains(string(payload), `"telemetry_timestamp":"2026-12-02T09:00:00Z"`) {
		t.Fatalf("telemetry timestamp missing from event: %s", payload)
	}

	line, err := maintenanceAlertLineProtocol(transition)
	if err != nil {
		t.Fatalf("maintenanceAlertLineProtocol: %v", err)
	}
	if strings.Contains(line, "telemetry_timestamp") {
		t.Fatalf("maintenance alert schema changed: %s", line)
	}

	// Transitions restored from storage have no telemetry time.
	transition.TelemetryTimestamp = time.Time{}
	payload, err = json.Marshal(newMaintenanceAlertEvent(transition))
	if err != nil {
		t.Fatalf("marshal restored maintenance alert event: %v", err)
	}
	if strings.Contains(string(payload), "telemetry_timestamp") {
		t.Fatalf("unknown telemetry time should be omitted: %s", payload)
	}
}
