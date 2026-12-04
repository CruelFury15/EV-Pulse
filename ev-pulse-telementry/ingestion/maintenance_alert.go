package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const maintenanceAlertMeasurement = "xmodel_maintenance_alerts"

const (
	MaintenanceAlertEventType          = "xmodel.maintenance_alert"
	MaintenanceAlertEventSchemaVersion = 1
	maintenanceAlertMaxWriteAttempts   = 3
	maintenanceAlertInitialBackoff     = 100 * time.Millisecond
)

type MaintenanceAlertState string

const (
	MaintenanceAlertNormal    MaintenanceAlertState = "NORMAL"
	MaintenanceAlertWarning   MaintenanceAlertState = "WARNING"
	MaintenanceAlertCritical  MaintenanceAlertState = "CRITICAL"
	MaintenanceAlertRecovered MaintenanceAlertState = "RECOVERED"
)

type MaintenanceAlertConfig struct {
	WarningProbabilityThreshold  float64
	RecoveryProbabilityThreshold float64
}

func defaultMaintenanceAlertConfig() MaintenanceAlertConfig {
	return MaintenanceAlertConfig{
		WarningProbabilityThreshold:  0.6,
		RecoveryProbabilityThreshold: 0.4,
	}
}

func maintenanceAlertConfigFromEnv() (MaintenanceAlertConfig, error) {
	config := defaultMaintenanceAlertConfig()
	var err error
	if config.WarningProbabilityThreshold, err = alertProbabilityEnv(
		"XMODEL_WARNING_PROBABILITY_THRESHOLD",
		config.WarningProbabilityThreshold,
	); err != nil {
		return config, err
	}
	if config.RecoveryProbabilityThreshold, err = alertProbabilityEnv(
		"XMODEL_RECOVERY_PROBABILITY_THRESHOLD",
		config.RecoveryProbabilityThreshold,
	); err != nil {
		return config, err
	}
	if err := config.validate(); err != nil {
		return config, err
	}
	return config, nil
}

func alertProbabilityEnv(name string, fallback float64) (float64, error) {
	raw, exists := os.LookupEnv(name)
	if !exists {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	return value, nil
}

func (c MaintenanceAlertConfig) validate() error {
	values := []struct {
		name  string
		value float64
	}{
		{"warning_probability_threshold", c.WarningProbabilityThreshold},
		{"recovery_probability_threshold", c.RecoveryProbabilityThreshold},
	}
	for _, value := range values {
		if math.IsNaN(value.value) || math.IsInf(value.value, 0) ||
			value.value < 0 || value.value > 1 {
			return fmt.Errorf("%s must be finite and within [0,1]", value.name)
		}
	}
	if c.RecoveryProbabilityThreshold >= c.WarningProbabilityThreshold {
		return errors.New("recovery_probability_threshold must be below warning_probability_threshold")
	}
	return nil
}

type MaintenanceAlertTransition struct {
	VehicleID            string
	AlertID              string
	PreviousState        MaintenanceAlertState
	CurrentState         MaintenanceAlertState
	FailureProbability   float64
	RULPredictedHours    float64
	RULConservativeHours float64
	ModelTimestamp       time.Time
	TelemetryTimestamp   time.Time
	InferenceCompletedAt time.Time
	TransitionTimestamp  time.Time
}

type MaintenanceAlertEvent struct {
	EventType            string                `json:"event_type"`
	SchemaVersion        int                   `json:"schema_version"`
	VehicleID            string                `json:"vehicle_id"`
	AlertID              string                `json:"alert_id"`
	PreviousState        MaintenanceAlertState `json:"previous_state"`
	CurrentState         MaintenanceAlertState `json:"current_state"`
	FailureProbability   float64               `json:"failure_probability"`
	RULPredictedHours    float64               `json:"rul_predicted_hours"`
	RULConservativeHours float64               `json:"rul_conservative_hours"`
	ModelTimestamp       time.Time             `json:"model_timestamp"`
	TelemetryTimestamp   *time.Time            `json:"telemetry_timestamp,omitempty"`
	InferenceCompletedAt time.Time             `json:"inference_completed_at"`
	TransitionTimestamp  time.Time             `json:"transition_timestamp"`
}

func newMaintenanceAlertEvent(
	transition MaintenanceAlertTransition,
) MaintenanceAlertEvent {
	return MaintenanceAlertEvent{
		EventType:            MaintenanceAlertEventType,
		SchemaVersion:        MaintenanceAlertEventSchemaVersion,
		VehicleID:            transition.VehicleID,
		AlertID:              transition.AlertID,
		PreviousState:        transition.PreviousState,
		CurrentState:         transition.CurrentState,
		FailureProbability:   transition.FailureProbability,
		RULPredictedHours:    transition.RULPredictedHours,
		RULConservativeHours: transition.RULConservativeHours,
		ModelTimestamp:       transition.ModelTimestamp,
		TelemetryTimestamp:   optionalTimestamp(transition.TelemetryTimestamp),
		InferenceCompletedAt: transition.InferenceCompletedAt,
		TransitionTimestamp:  transition.TransitionTimestamp,
	}
}

func (t MaintenanceAlertTransition) validate() error {
	if strings.TrimSpace(t.VehicleID) == "" ||
		strings.IndexFunc(t.VehicleID, unicode.IsControl) >= 0 {
		return errors.New("maintenance alert vehicle_id is required and must not contain control characters")
	}
	if strings.TrimSpace(t.AlertID) == "" ||
		strings.IndexFunc(t.AlertID, unicode.IsControl) >= 0 {
		return errors.New("maintenance alert alert_id is required and must not contain control characters")
	}
	if !validMaintenanceAlertState(t.PreviousState) ||
		!validMaintenanceAlertState(t.CurrentState) ||
		t.PreviousState == t.CurrentState {
		return errors.New("maintenance alert transition states are invalid")
	}
	if t.ModelTimestamp.IsZero() ||
		t.InferenceCompletedAt.IsZero() ||
		t.TransitionTimestamp.IsZero() {
		return errors.New("maintenance alert timestamps are required")
	}
	values := []struct {
		name  string
		value float64
	}{
		{"failure_probability", t.FailureProbability},
		{"rul_predicted_hours", t.RULPredictedHours},
		{"rul_conservative_hours", t.RULConservativeHours},
	}
	for _, value := range values {
		if math.IsNaN(value.value) || math.IsInf(value.value, 0) {
			return fmt.Errorf("maintenance alert %s must be finite", value.name)
		}
	}
	if t.FailureProbability < 0 || t.FailureProbability > 1 ||
		t.RULPredictedHours < 0 || t.RULConservativeHours < 0 {
		return errors.New("maintenance alert contains values outside valid ranges")
	}
	return nil
}

func validMaintenanceAlertState(state MaintenanceAlertState) bool {
	switch state {
	case MaintenanceAlertNormal,
		MaintenanceAlertWarning,
		MaintenanceAlertCritical,
		MaintenanceAlertRecovered:
		return true
	default:
		return false
	}
}

type MaintenanceAlertWriter interface {
	WriteMaintenanceAlert(context.Context, MaintenanceAlertTransition) (bool, error)
}

type InfluxMaintenanceAlertWriter struct {
	client   *http.Client
	endpoint string
	token    string
	writeMu  sync.Mutex
}

func NewInfluxMaintenanceAlertWriter(
	client *http.Client,
	endpoint string,
	token string,
) *InfluxMaintenanceAlertWriter {
	return &InfluxMaintenanceAlertWriter{
		client:   client,
		endpoint: endpoint,
		token:    token,
	}
}

func maintenanceAlertLineProtocol(
	transition MaintenanceAlertTransition,
) (string, error) {
	if err := transition.validate(); err != nil {
		return "", err
	}
	modelTimestamp := transition.ModelTimestamp.UTC().Format(time.RFC3339Nano)
	inferenceCompletedAt := transition.InferenceCompletedAt.UTC().Format(time.RFC3339Nano)
	transitionTimestamp := transition.TransitionTimestamp.UTC()
	fields := []string{
		fmt.Sprintf(`previous_state="%s"`, escapeFieldString(string(transition.PreviousState))),
		fmt.Sprintf(`current_state="%s"`, escapeFieldString(string(transition.CurrentState))),
		"failure_probability=" + strconv.FormatFloat(transition.FailureProbability, 'f', -1, 64),
		"rul_predicted_hours=" + strconv.FormatFloat(transition.RULPredictedHours, 'f', -1, 64),
		"rul_conservative_hours=" + strconv.FormatFloat(transition.RULConservativeHours, 'f', -1, 64),
		fmt.Sprintf(`model_timestamp="%s"`, escapeFieldString(modelTimestamp)),
		fmt.Sprintf(`inference_completed_at="%s"`, escapeFieldString(inferenceCompletedAt)),
		fmt.Sprintf(`transition_timestamp="%s"`, escapeFieldString(transitionTimestamp.Format(time.RFC3339Nano))),
	}

	return fmt.Sprintf(
		"%s,vehicle_id=%s,alert_id=%s %s %d",
		maintenanceAlertMeasurement,
		escapeTag(transition.VehicleID),
		escapeTag(transition.AlertID),
		strings.Join(fields, ","),
		transition.ModelTimestamp.UnixNano(),
	), nil
}

func maintenanceAlertExistsQuery(transition MaintenanceAlertTransition) string {
	return fmt.Sprintf(
		"SELECT vehicle_id FROM %s WHERE vehicle_id = '%s' AND alert_id = '%s' AND time = TIMESTAMP '%s' LIMIT 1",
		maintenanceAlertMeasurement,
		escapeSQLString(transition.VehicleID),
		escapeSQLString(transition.AlertID),
		transition.ModelTimestamp.UTC().Format(time.RFC3339Nano),
	)
}

func isMissingMaintenanceAlertTable(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}

	message := strings.ToLower(string(body))

	return strings.Contains(message, "xmodel_maintenance_alerts") &&
		(strings.Contains(message, "not found") ||
			strings.Contains(message, "does not exist"))
}

func (w *InfluxMaintenanceAlertWriter) WriteMaintenanceAlert(
	ctx context.Context,
	transition MaintenanceAlertTransition,
) (bool, error) {
	if w == nil || w.client == nil {
		return false, errors.New("InfluxDB maintenance alert writer requires an HTTP client")
	}
	if ctx == nil {
		return false, errors.New("InfluxDB maintenance alert write requires a context")
	}
	if strings.TrimSpace(w.endpoint) == "" {
		return false, errors.New("InfluxDB maintenance alert write endpoint is required")
	}
	line, err := maintenanceAlertLineProtocol(transition)
	if err != nil {
		return false, err
	}

	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	// Point identity is measurement + vehicle_id/alert_id tags + ModelTimestamp.
	// The check-and-write is serialized in this process only; InfluxDB does not
	// provide a cross-process transaction for this idempotency check.
	exists, err := w.maintenanceAlertExists(ctx, transition)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		w.endpoint,
		strings.NewReader(line),
	)
	if err != nil {
		return false, fmt.Errorf("create InfluxDB maintenance alert request: %w", err)
	}
	request.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if w.token != "" {
		request.Header.Set("Authorization", "Bearer "+w.token)
	}
	response, err := w.client.Do(request)
	if err != nil {
		return false, fmt.Errorf(
			"execute InfluxDB maintenance alert request: %w",
			withoutRequestURL(err),
		)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK ||
		response.StatusCode >= http.StatusMultipleChoices {
		return false, fmt.Errorf(
			"InfluxDB maintenance alert write returned %s",
			response.Status,
		)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return false, fmt.Errorf("drain InfluxDB maintenance alert response: %w", err)
	}
	return true, nil
}

func (w *InfluxMaintenanceAlertWriter) maintenanceAlertExists(
	ctx context.Context,
	transition MaintenanceAlertTransition,
) (bool, error) {
	queryEndpoint, err := predictionQueryEndpoint(
		w.endpoint,
		maintenanceAlertExistsQuery(transition),
	)
	if err != nil {
		return false, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, queryEndpoint, nil)
	if err != nil {
		return false, fmt.Errorf("create maintenance alert idempotency query: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	if w.token != "" {
		request.Header.Set("Authorization", "Bearer "+w.token)
	}
	response, err := w.client.Do(request)
	if err != nil {
		return false, fmt.Errorf(
			"execute maintenance alert idempotency query: %w",
			withoutRequestURL(err),
		)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK ||
		response.StatusCode >= http.StatusMultipleChoices {

		body, readErr := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		if readErr != nil {
			return false, fmt.Errorf(
				"read maintenance alert idempotency error response: %w",
				readErr,
			)
		}

		if isMissingMaintenanceAlertTable(response.StatusCode, body) {
			return false, nil
		}

		return false, fmt.Errorf(
			"InfluxDB maintenance alert idempotency query returned %s: %s",
			response.Status,
			strings.TrimSpace(string(body)),
		)
	}

	var row struct {
		VehicleID string `json:"vehicle_id"`
	}
	if err := json.NewDecoder(response.Body).Decode(&row); err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, fmt.Errorf("decode maintenance alert idempotency query: %w", err)
	}
	if row.VehicleID != transition.VehicleID {
		return false, fmt.Errorf(
			"maintenance alert idempotency query returned unexpected vehicle_id %q",
			row.VehicleID,
		)
	}
	return true, nil
}

type MaintenanceAlertPersistenceMetrics struct {
	Attempts      uint64
	Succeeded     uint64
	Duplicates    uint64
	Failed        uint64
	TotalDuration time.Duration
}

type MaintenanceAlertPersister struct {
	writer  MaintenanceAlertWriter
	mu      sync.Mutex
	metrics MaintenanceAlertPersistenceMetrics
}

func NewMaintenanceAlertPersister(writer MaintenanceAlertWriter) *MaintenanceAlertPersister {
	return &MaintenanceAlertPersister{writer: writer}
}

func (p *MaintenanceAlertPersister) Persist(
	ctx context.Context,
	transition MaintenanceAlertTransition,
) (bool, error) {
	if p == nil {
		return false, errors.New("maintenance alert persister is nil")
	}
	if ctx == nil {
		return false, errors.New("maintenance alert persistence requires a context")
	}
	if err := transition.validate(); err != nil {
		return false, fmt.Errorf("validate maintenance alert transition: %w", err)
	}
	startedAt := time.Now()
	var err error
	for attempt := 1; attempt <= maintenanceAlertMaxWriteAttempts; attempt++ {
		p.mu.Lock()
		p.metrics.Attempts++
		p.mu.Unlock()

		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		if p.writer == nil {
			err = errors.New("maintenance alert writer is nil")
		} else {
			var written bool
			written, err = p.writer.WriteMaintenanceAlert(ctx, transition)
			if err == nil {
				p.mu.Lock()
				p.metrics.TotalDuration += time.Since(startedAt)
				if written {
					p.metrics.Succeeded++
				} else {
					p.metrics.Duplicates++
				}
				p.mu.Unlock()
				return written, nil
			}
		}

		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		if attempt == maintenanceAlertMaxWriteAttempts {
			break
		}
		delay := maintenanceAlertInitialBackoff * time.Duration(1<<(attempt-1))
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			err = ctx.Err()
		}
		if err != nil && ctx.Err() != nil {
			break
		}
	}

	p.mu.Lock()
	p.metrics.TotalDuration += time.Since(startedAt)
	p.metrics.Failed++
	p.mu.Unlock()
	return false, fmt.Errorf(
		"persist maintenance alert transition after at most %d attempts: %w",
		maintenanceAlertMaxWriteAttempts,
		err,
	)
}

func (p *MaintenanceAlertPersister) Metrics() MaintenanceAlertPersistenceMetrics {
	if p == nil {
		return MaintenanceAlertPersistenceMetrics{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.metrics
}

type MaintenanceAlertSnapshot struct {
	VehicleID          string
	AlertID            string
	CurrentState       MaintenanceAlertState
	CreatedAt          time.Time
	LastModelTimestamp time.Time
	History            []MaintenanceAlertTransition
}

type pendingMaintenanceAlert struct {
	done chan struct{}
}

type maintenanceAlertVehicle struct {
	mu       sync.Mutex
	snapshot MaintenanceAlertSnapshot
	pending  *pendingMaintenanceAlert
}

type MaintenanceAlertEngine struct {
	config       MaintenanceAlertConfig
	persister    *MaintenanceAlertPersister
	modelHistory *ModelHistoryManager
	statesMu     sync.RWMutex
	states       map[string]*maintenanceAlertVehicle
}

func NewMaintenanceAlertEngine(
	config MaintenanceAlertConfig,
	persister *MaintenanceAlertPersister,
	modelHistory ...*ModelHistoryManager,
) (*MaintenanceAlertEngine, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	if persister == nil {
		return nil, errors.New("maintenance alert persister is required")
	}
	engine := &MaintenanceAlertEngine{
		config:    config,
		persister: persister,
		states:    make(map[string]*maintenanceAlertVehicle),
	}
	if len(modelHistory) > 0 {
		engine.modelHistory = modelHistory[0]
	}
	return engine, nil
}

func (e *MaintenanceAlertEngine) vehicle(vehicleID string) *maintenanceAlertVehicle {
	e.statesMu.RLock()
	state := e.states[vehicleID]
	e.statesMu.RUnlock()
	if state != nil {
		return state
	}

	e.statesMu.Lock()
	defer e.statesMu.Unlock()
	state = e.states[vehicleID]
	if state == nil {
		state = &maintenanceAlertVehicle{
			snapshot: MaintenanceAlertSnapshot{
				VehicleID:    vehicleID,
				CurrentState: MaintenanceAlertNormal,
			},
		}
		e.states[vehicleID] = state
	}
	return state
}

func (e *MaintenanceAlertEngine) EvaluateAndPersist(
	ctx context.Context,
	result PredictionResult,
) (*MaintenanceAlertTransition, bool, error) {
	if e == nil {
		return nil, false, errors.New("maintenance alert engine is nil")
	}
	if ctx == nil {
		return nil, false, errors.New("maintenance alert evaluation requires a context")
	}
	if err := validatePredictionResult(result); err != nil {
		return nil, false, fmt.Errorf("validate prediction for maintenance alert: %w", err)
	}
	if e.modelHistory != nil {
		readings := e.modelHistory.Readings(result.VehicleID)
		latest := latestModelTimestamp(readings)
		if latest.IsZero() || !latest.Equal(result.ModelTimestamp) {
			return nil, false, nil
		}
	}

	state := e.vehicle(result.VehicleID)
	for {
		state.mu.Lock()
		if state.pending != nil {
			done := state.pending.done
			state.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		if !state.snapshot.LastModelTimestamp.IsZero() &&
			!result.ModelTimestamp.After(state.snapshot.LastModelTimestamp) {
			state.mu.Unlock()
			return nil, false, nil
		}

		previous := state.snapshot.CurrentState
		current := nextMaintenanceAlertState(previous, result, e.config)
		if current == previous {
			state.snapshot.LastModelTimestamp = result.ModelTimestamp
			state.mu.Unlock()
			return nil, false, nil
		}

		alertID := state.snapshot.AlertID
		createdAt := state.snapshot.CreatedAt
		if (current == MaintenanceAlertWarning || current == MaintenanceAlertCritical) &&
			(previous == MaintenanceAlertNormal || previous == MaintenanceAlertRecovered) {
			alertID = deterministicMaintenanceAlertID(result.VehicleID, result.ModelTimestamp)
			createdAt = result.InferenceCompletedAt.UTC()
		}
		if alertID == "" {
			alertID = deterministicMaintenanceAlertID(result.VehicleID, result.ModelTimestamp)
			createdAt = result.InferenceCompletedAt.UTC()
		}

		transition := MaintenanceAlertTransition{
			VehicleID:            result.VehicleID,
			AlertID:              alertID,
			PreviousState:        previous,
			CurrentState:         current,
			FailureProbability:   result.FailureProbability,
			RULPredictedHours:    result.RULPredictedHours,
			RULConservativeHours: result.RULConservativeHours,
			ModelTimestamp:       result.ModelTimestamp,
			TelemetryTimestamp:   result.TelemetryTimestamp,
			InferenceCompletedAt: result.InferenceCompletedAt,
			TransitionTimestamp:  result.InferenceCompletedAt,
		}
		if err := transition.validate(); err != nil {
			state.mu.Unlock()
			return nil, false, err
		}
		pending := &pendingMaintenanceAlert{done: make(chan struct{})}
		state.pending = pending
		state.mu.Unlock()

		written, err := e.persister.Persist(ctx, transition)

		state.mu.Lock()
		if err == nil {
			state.snapshot.CurrentState = current
			state.snapshot.AlertID = alertID
			state.snapshot.CreatedAt = createdAt
			state.snapshot.LastModelTimestamp = result.ModelTimestamp
			state.snapshot.History = append(state.snapshot.History, transition)
		}
		state.pending = nil
		close(pending.done)
		state.mu.Unlock()
		if err != nil {
			return nil, false, err
		}
		return &transition, written, nil
	}
}

func nextMaintenanceAlertState(
	current MaintenanceAlertState,
	result PredictionResult,
	config MaintenanceAlertConfig,
) MaintenanceAlertState {
	if result.IsCritical {
		return MaintenanceAlertCritical
	}
	if result.FailureProbability >= config.WarningProbabilityThreshold {
		return MaintenanceAlertWarning
	}
	if current == MaintenanceAlertWarning || current == MaintenanceAlertCritical {
		if result.FailureProbability <= config.RecoveryProbabilityThreshold {
			return MaintenanceAlertRecovered
		}
		return current
	}
	return MaintenanceAlertNormal
}

func deterministicMaintenanceAlertID(vehicleID string, modelTimestamp time.Time) string {
	identity := vehicleID + "\x00" + modelTimestamp.UTC().Format(time.RFC3339Nano)
	sum := sha256.Sum256([]byte(identity))
	return "alert-" + hex.EncodeToString(sum[:16])
}

func (e *MaintenanceAlertEngine) Snapshot(vehicleID string) (MaintenanceAlertSnapshot, bool) {
	if e == nil {
		return MaintenanceAlertSnapshot{}, false
	}
	e.statesMu.RLock()
	state := e.states[vehicleID]
	e.statesMu.RUnlock()
	if state == nil {
		return MaintenanceAlertSnapshot{}, false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	snapshot := state.snapshot
	snapshot.History = append([]MaintenanceAlertTransition(nil), state.snapshot.History...)
	return snapshot, true
}

func (e *MaintenanceAlertEngine) VehicleCount() int {
	if e == nil {
		return 0
	}
	e.statesMu.RLock()
	defer e.statesMu.RUnlock()
	return len(e.states)
}

func (e *MaintenanceAlertEngine) Restore(
	transitions []MaintenanceAlertTransition,
) error {
	if e == nil {
		return errors.New("maintenance alert engine is nil")
	}
	ordered := append([]MaintenanceAlertTransition(nil), transitions...)
	for _, transition := range ordered {
		if err := transition.validate(); err != nil {
			return fmt.Errorf("invalid restored maintenance alert transition: %w", err)
		}
	}
	sortMaintenanceAlertTransitions(ordered)
	for _, transition := range ordered {
		state := e.vehicle(transition.VehicleID)
		state.mu.Lock()
		if !state.snapshot.LastModelTimestamp.IsZero() {
			if transition.ModelTimestamp.Equal(state.snapshot.LastModelTimestamp) {
				if len(state.snapshot.History) > 0 &&
					state.snapshot.History[len(state.snapshot.History)-1] == transition {
					state.mu.Unlock()
					continue
				}
				state.mu.Unlock()
				return fmt.Errorf(
					"conflicting maintenance alert transitions for vehicle %s at %s",
					transition.VehicleID,
					transition.ModelTimestamp.Format(time.RFC3339Nano),
				)
			}
			if !transition.ModelTimestamp.After(state.snapshot.LastModelTimestamp) {
				state.mu.Unlock()
				return fmt.Errorf("restored maintenance alert history is out of order")
			}
			if transition.PreviousState != state.snapshot.CurrentState {
				state.mu.Unlock()
				return fmt.Errorf(
					"restored maintenance alert state discontinuity for vehicle %s",
					transition.VehicleID,
				)
			}
		} else {
			state.snapshot.CurrentState = transition.PreviousState
		}
		if (transition.CurrentState == MaintenanceAlertWarning ||
			transition.CurrentState == MaintenanceAlertCritical) &&
			(transition.PreviousState == MaintenanceAlertNormal ||
				transition.PreviousState == MaintenanceAlertRecovered) {
			state.snapshot.CreatedAt = transition.TransitionTimestamp
		}
		state.snapshot.AlertID = transition.AlertID
		state.snapshot.CurrentState = transition.CurrentState
		state.snapshot.LastModelTimestamp = transition.ModelTimestamp
		state.snapshot.History = append(state.snapshot.History, transition)
		state.mu.Unlock()
	}
	return nil
}

func persistPredictionAndMaintenanceAlert(
	ctx context.Context,
	predictionPersister *PredictionPersister,
	alertEngine *MaintenanceAlertEngine,
	hub *Hub,
	result PredictionResult,
) (
	predictionWritten bool,
	alertTransitionWritten bool,
	slowPredictionClients int,
	slowAlertClients int,
	predictionErr error,
	alertErr error,
) {
	predictionWritten, predictionErr = predictionPersister.PersistWithOutcome(ctx, result)
	if predictionErr != nil {
		return predictionWritten, false, 0, 0, predictionErr, nil
	}
	if predictionWritten {
		slowPredictionClients = hub.BroadcastPrediction(newPredictionEvent(result))
	}

	transition, written, err := alertEngine.EvaluateAndPersist(ctx, result)
	if err != nil {
		return predictionWritten, false, slowPredictionClients, 0, nil, err
	}
	if written && transition != nil {
		alertTransitionWritten = true
		slowAlertClients = hub.BroadcastMaintenanceAlert(
			newMaintenanceAlertEvent(*transition),
		)
	}
	return
}

func sortMaintenanceAlertTransitions(transitions []MaintenanceAlertTransition) {
	sort.SliceStable(transitions, func(i, j int) bool {
		if transitions[i].VehicleID != transitions[j].VehicleID {
			return transitions[i].VehicleID < transitions[j].VehicleID
		}
		return transitions[i].ModelTimestamp.Before(transitions[j].ModelTimestamp)
	})
}

const maintenanceAlertHistoryQuery = `
SELECT vehicle_id, alert_id, previous_state, current_state,
       failure_probability, rul_predicted_hours, rul_conservative_hours,
       model_timestamp, inference_completed_at, transition_timestamp
FROM xmodel_maintenance_alerts
`

func loadMaintenanceAlertHistory(
	ctx context.Context,
	client *http.Client,
	writeEndpoint string,
	token string,
) ([]MaintenanceAlertTransition, error) {
	queryEndpoint, err := predictionQueryEndpoint(writeEndpoint, maintenanceAlertHistoryQuery)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, queryEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create maintenance alert history query: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf(
			"load maintenance alert history: %w",
			withoutRequestURL(err),
		)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK ||
		response.StatusCode >= http.StatusMultipleChoices {

		body, readErr := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		if readErr != nil {
			return nil, fmt.Errorf(
				"read maintenance alert history error response: %w",
				readErr,
			)
		}

		if isMissingMaintenanceAlertTable(response.StatusCode, body) {
			log.Printf(
				"maintenance alert history recovery skipped: %s does not exist yet",
				maintenanceAlertMeasurement,
			)
			return nil, nil
		}

		return nil, fmt.Errorf(
			"load maintenance alert history returned %s: %s",
			response.Status,
			strings.TrimSpace(string(body)),
		)
	}

	type maintenanceAlertRow struct {
		VehicleID            string  `json:"vehicle_id"`
		AlertID              string  `json:"alert_id"`
		PreviousState        string  `json:"previous_state"`
		CurrentState         string  `json:"current_state"`
		FailureProbability   float64 `json:"failure_probability"`
		RULPredictedHours    float64 `json:"rul_predicted_hours"`
		RULConservativeHours float64 `json:"rul_conservative_hours"`
		ModelTimestamp       string  `json:"model_timestamp"`
		InferenceCompletedAt string  `json:"inference_completed_at"`
		TransitionTimestamp  string  `json:"transition_timestamp"`
	}
	parseTimestamp := func(name, value string) (time.Time, error) {
		timestamp, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid maintenance alert %s: %w", name, err)
		}
		return timestamp, nil
	}

	var transitions []MaintenanceAlertTransition
	decoder := json.NewDecoder(response.Body)
	for {
		var row maintenanceAlertRow
		if err := decoder.Decode(&row); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode maintenance alert history row: %w", err)
		}
		modelTimestamp, err := parseTimestamp("model_timestamp", row.ModelTimestamp)
		if err != nil {
			return nil, err
		}
		inferenceCompletedAt, err := parseTimestamp(
			"inference_completed_at",
			row.InferenceCompletedAt,
		)
		if err != nil {
			return nil, err
		}
		transitionTimestamp, err := parseTimestamp(
			"transition_timestamp",
			row.TransitionTimestamp,
		)
		if err != nil {
			return nil, err
		}
		transition := MaintenanceAlertTransition{
			VehicleID:            row.VehicleID,
			AlertID:              row.AlertID,
			PreviousState:        MaintenanceAlertState(row.PreviousState),
			CurrentState:         MaintenanceAlertState(row.CurrentState),
			FailureProbability:   row.FailureProbability,
			RULPredictedHours:    row.RULPredictedHours,
			RULConservativeHours: row.RULConservativeHours,
			ModelTimestamp:       modelTimestamp,
			InferenceCompletedAt: inferenceCompletedAt,
			TransitionTimestamp:  transitionTimestamp,
		}
		if err := transition.validate(); err != nil {
			return nil, fmt.Errorf("invalid maintenance alert history row: %w", err)
		}
		transitions = append(transitions, transition)
	}
	sortMaintenanceAlertTransitions(transitions)
	return transitions, nil
}
