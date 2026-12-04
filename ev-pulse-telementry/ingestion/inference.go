package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const minimumInferenceHistory = 97

type InferenceConfig struct {
	Enabled        bool
	Endpoint       string
	Token          string
	QueueCapacity  int
	Workers        int
	RequestTimeout time.Duration
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

func defaultInferenceConfig() InferenceConfig {
	return InferenceConfig{
		Enabled:        true,
		Endpoint:       "http://localhost:5001/predict",
		QueueCapacity:  64,
		Workers:        2,
		RequestTimeout: 10 * time.Second,
		MaxAttempts:    3,
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     2 * time.Second,
	}
}

func inferenceConfigFromEnv() (InferenceConfig, error) {
	config := defaultInferenceConfig()
	var err error

	if value, ok := os.LookupEnv("XMODEL_INFERENCE_ENABLED"); ok {
		config.Enabled, err = strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return config, fmt.Errorf("invalid XMODEL_INFERENCE_ENABLED: %w", err)
		}
	}
	if value := strings.TrimSpace(os.Getenv("XMODEL_PREDICT_URL")); value != "" {
		config.Endpoint = value
	}
	config.Token = os.Getenv("XMODEL_API_TOKEN")
	if config.Token != "" {
		if err := validateSecretCharacters("XMODEL_API_TOKEN", config.Token); err != nil {
			return config, err
		}
	}
	if config.QueueCapacity, err = inferenceEnvInt(
		"XMODEL_INFERENCE_QUEUE_CAPACITY",
		config.QueueCapacity,
	); err != nil {
		return config, err
	}
	if config.Workers, err = inferenceEnvInt(
		"XMODEL_INFERENCE_WORKERS",
		config.Workers,
	); err != nil {
		return config, err
	}
	if config.MaxAttempts, err = inferenceEnvInt(
		"XMODEL_INFERENCE_MAX_ATTEMPTS",
		config.MaxAttempts,
	); err != nil {
		return config, err
	}
	if config.RequestTimeout, err = inferenceEnvDuration(
		"XMODEL_INFERENCE_TIMEOUT",
		config.RequestTimeout,
	); err != nil {
		return config, err
	}
	if config.InitialBackoff, err = inferenceEnvDuration(
		"XMODEL_INFERENCE_INITIAL_BACKOFF",
		config.InitialBackoff,
	); err != nil {
		return config, err
	}
	if config.MaxBackoff, err = inferenceEnvDuration(
		"XMODEL_INFERENCE_MAX_BACKOFF",
		config.MaxBackoff,
	); err != nil {
		return config, err
	}

	if err := config.validate(); err != nil {
		return config, err
	}
	mode, err := runtimeModeFromEnv()
	if err != nil {
		return config, err
	}
	if config.Enabled && mode == productionMode {
		if err := validateSecret("XMODEL_API_TOKEN", config.Token, 32); err != nil {
			return config, err
		}
		parsed, _ := url.Parse(config.Endpoint)
		if parsed.Scheme != "https" && !isLoopbackHost(parsed.Hostname()) {
			return config, errors.New("XMODEL_PREDICT_URL must use https for non-loopback hosts in production")
		}
	}
	return config, nil
}

func inferenceEnvInt(name string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	return parsed, nil
}

func inferenceEnvDuration(name string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	return parsed, nil
}

func (c InferenceConfig) validate() error {
	if c.QueueCapacity < 1 {
		return errors.New("inference queue capacity must be positive")
	}
	if c.Workers < 1 {
		return errors.New("inference worker count must be positive")
	}
	if c.RequestTimeout <= 0 {
		return errors.New("inference request timeout must be positive")
	}
	if c.MaxAttempts < 1 {
		return errors.New("inference maximum attempts must be positive")
	}
	if c.InitialBackoff < 0 || c.MaxBackoff < c.InitialBackoff {
		return errors.New("inference backoff durations are invalid")
	}
	parsed, err := url.ParseRequestURI(c.Endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		!strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/predict") {
		return errors.New("inference endpoint must be an absolute URL ending in /predict")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("inference endpoint must use http or https")
	}
	if err := validateURLPort(parsed); err != nil {
		return errors.New("inference endpoint has an invalid port")
	}
	if err := validateCredentialFreeURL(parsed); err != nil {
		return err
	}
	return nil
}

type PredictionThresholds struct {
	CriticalRULHours float64 `json:"critical_rul_h"`
	Classifier       float64 `json:"cls_threshold"`
	SafetyMargin     float64 `json:"safety_margin_h"`
}

type PredictionResult struct {
	ScooterID            string
	ModelTimestamp       time.Time
	TelemetryTimestamp   time.Time
	InferenceCompletedAt time.Time
	VehicleID            string
	RULPredictedHours    float64
	RULConservativeHours float64
	FailureProbability   float64
	IsCritical           bool
	MaintenanceAlert     bool
	AlertMessage         string
	ThresholdsUsed       PredictionThresholds
}

type PredictionResultHandler func(PredictionResult)

type InferenceScheduleOutcome string

const (
	InferenceScheduled   InferenceScheduleOutcome = "scheduled"
	InferenceCoalesced   InferenceScheduleOutcome = "coalesced"
	InferenceDisabled    InferenceScheduleOutcome = "disabled"
	InferenceNotEligible InferenceScheduleOutcome = "not_eligible"
	InferenceRejected    InferenceScheduleOutcome = "rejected"
)

type InferenceMetrics struct {
	JobsScheduled        uint64
	JobsCoalesced        uint64
	QueueSaturated       uint64
	Attempts             uint64
	Successful           uint64
	Failed               uint64
	Retries              uint64
	StaleJobs            uint64
	QueueDepth           int
	ActiveWorkers        int
	TotalDuration        time.Duration
	LastSuccessByScooter map[string]time.Time
}

type inferenceJobState struct {
	queued      bool
	running     bool
	pending     bool
	lastSuccess time.Time
}

type InferenceScheduler struct {
	config  InferenceConfig
	history *ModelHistoryManager
	client  *http.Client
	handler PredictionResultHandler
	queue   chan string

	mu          sync.Mutex
	states      map[string]*inferenceJobState
	metrics     InferenceMetrics
	started     bool
	accepting   bool
	ctx         context.Context
	cancel      context.CancelFunc
	workersDone chan struct{}
	workerGroup sync.WaitGroup
}

func NewInferenceScheduler(
	config InferenceConfig,
	history *ModelHistoryManager,
	handler PredictionResultHandler,
) (*InferenceScheduler, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	if history == nil {
		return nil, errors.New("model history manager is required")
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          config.Workers * 2,
		MaxIdleConnsPerHost:   config.Workers,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: config.RequestTimeout,
	}
	return &InferenceScheduler{
		config:  config,
		history: history,
		client: &http.Client{
			Transport: transport,
			Timeout:   config.RequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		handler: handler,
		queue:   make(chan string, config.QueueCapacity),
		states:  make(map[string]*inferenceJobState),
	}, nil
}

func (s *InferenceScheduler) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("inference scheduler already started")
	}

	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.workersDone = make(chan struct{})
	s.started = true
	s.accepting = s.config.Enabled
	for i := 0; i < s.config.Workers && s.config.Enabled; i++ {
		s.workerGroup.Add(1)
		go s.worker()
	}
	go func() {
		s.workerGroup.Wait()
		close(s.workersDone)
	}()
	return nil
}

func (s *InferenceScheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.accepting = false
	cancel := s.cancel
	done := s.workersDone
	started := s.started
	s.mu.Unlock()

	if !started {
		return nil
	}
	cancel()
	select {
	case <-done:
		s.client.CloseIdleConnections()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *InferenceScheduler) Schedule(scooterID string) InferenceScheduleOutcome {
	if strings.TrimSpace(scooterID) == "" ||
		s.history.Count(scooterID) < minimumInferenceHistory {
		return InferenceNotEligible
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.config.Enabled {
		return InferenceDisabled
	}
	if !s.started || !s.accepting {
		return InferenceRejected
	}

	state := s.stateLocked(scooterID)
	if state.queued || state.running {
		state.pending = state.pending || state.running
		s.metrics.JobsCoalesced++
		return InferenceCoalesced
	}
	return s.queueLocked(scooterID, state)
}

func (s *InferenceScheduler) stateLocked(scooterID string) *inferenceJobState {
	state := s.states[scooterID]
	if state == nil {
		state = &inferenceJobState{}
		s.states[scooterID] = state
	}
	return state
}

func (s *InferenceScheduler) queueLocked(
	scooterID string,
	state *inferenceJobState,
) InferenceScheduleOutcome {
	select {
	case s.queue <- scooterID:
		state.queued = true
		s.metrics.JobsScheduled++
		return InferenceScheduled
	default:
		s.metrics.QueueSaturated++
		log.Printf(
			"xmodel inference scheduling rejected reason=queue_saturated queue_depth=%d capacity=%d",
			len(s.queue),
			cap(s.queue),
		)
		return InferenceRejected
	}
}

func (s *InferenceScheduler) Metrics() InferenceMetrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := s.metrics
	result.QueueDepth = len(s.queue)
	result.LastSuccessByScooter = make(map[string]time.Time)
	for scooterID, state := range s.states {
		if !state.lastSuccess.IsZero() {
			result.LastSuccessByScooter[scooterID] = state.lastSuccess
		}
	}
	return result
}

func (s *InferenceScheduler) worker() {
	defer s.workerGroup.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case scooterID := <-s.queue:
			if s.ctx.Err() != nil {
				return
			}
			if !s.beginJob(scooterID) {
				continue
			}
			s.processJob(scooterID)
		}
	}
}

func (s *InferenceScheduler) beginJob(scooterID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[scooterID]
	if state == nil || !state.queued || state.running {
		return false
	}
	state.queued = false
	state.running = true
	s.metrics.ActiveWorkers++
	return true
}

func (s *InferenceScheduler) processJob(scooterID string) {
	readings := s.history.Readings(scooterID)
	if err := validateInferenceSnapshot(scooterID, readings); err != nil {
		log.Printf("xmodel inference skipped reason=history_not_eligible scooter_id=%s error=%v", scooterID, err)
		s.finishJob(scooterID, latestModelTimestamp(readings))
		return
	}

	latestTimestamp := *readings[len(readings)-1].ModelTimestamp
	latestTelemetryTimestamp := readings[len(readings)-1].Timestamp
	s.mu.Lock()
	state := s.states[scooterID]
	alreadyProcessed := !state.lastSuccess.IsZero() &&
		!latestTimestamp.After(state.lastSuccess)
	if alreadyProcessed {
		s.metrics.StaleJobs++
	}
	s.mu.Unlock()
	if alreadyProcessed {
		s.finishJob(scooterID, latestTimestamp)
		return
	}

	startedAt := time.Now()
	result, err := s.predictWithRetries(s.ctx, scooterID, readings)
	completedAt := time.Now()
	duration := completedAt.Sub(startedAt)
	s.mu.Lock()
	s.metrics.TotalDuration += duration
	if err != nil {
		s.metrics.Failed++
	} else {
		s.metrics.Successful++
		s.states[scooterID].lastSuccess = latestTimestamp
	}
	s.mu.Unlock()

	if err != nil {
		log.Printf(
			"xmodel inference failed scooter_id=%s model_timestamp=%s error=%v",
			scooterID,
			latestTimestamp.Format(time.RFC3339Nano),
			err,
		)
	} else if s.handler != nil {
		result.ScooterID = scooterID
		result.ModelTimestamp = latestTimestamp
		result.TelemetryTimestamp = latestTelemetryTimestamp
		result.InferenceCompletedAt = completedAt
		s.handler(result)
	}
	s.finishJob(scooterID, latestTimestamp)
}

func latestModelTimestamp(readings []Telemetry) time.Time {
	if len(readings) == 0 || readings[len(readings)-1].ModelTimestamp == nil {
		return time.Time{}
	}
	return *readings[len(readings)-1].ModelTimestamp
}

func (s *InferenceScheduler) finishJob(scooterID string, processed time.Time) {
	current := s.history.Readings(scooterID)
	hasNewer := processed.IsZero() ||
		(len(current) > 0 && current[len(current)-1].ModelTimestamp.After(processed))

	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[scooterID]
	if state == nil {
		return
	}
	state.running = false
	s.metrics.ActiveWorkers--
	needsAnother := state.pending || hasNewer
	state.pending = false
	if needsAnother && s.accepting {
		s.queueLocked(scooterID, state)
	}
}

type xmodelPredictRequest struct {
	VehicleID string          `json:"vehicle_id"`
	Readings  []xmodelReading `json:"readings"`
}

type xmodelReading struct {
	Timestamp          time.Time `json:"Timestamp"`
	MotorTemperature   float64   `json:"Motor_Temperature"`
	BatteryTemperature float64   `json:"Battery_Temperature"`
	MotorVibration     float64   `json:"Motor_Vibration"`
	SoH                float64   `json:"SoH"`
	PowerConsumption   float64   `json:"Power_Consumption"`
	LoadWeight         float64   `json:"Load_Weight"`
	MotorTorque        float64   `json:"Motor_Torque"`
	BrakePadWear       float64   `json:"Brake_Pad_Wear"`
}

type xmodelThresholdsWire struct {
	CriticalRULHours *float64 `json:"critical_rul_h"`
	Classifier       *float64 `json:"cls_threshold"`
	SafetyMargin     *float64 `json:"safety_margin_h"`
}

type xmodelPredictionWire struct {
	VehicleID            *string               `json:"vehicle_id"`
	RULPredictedHours    *float64              `json:"rul_predicted_hours"`
	RULConservativeHours *float64              `json:"rul_conservative_hours"`
	FailureProbability   *float64              `json:"failure_probability"`
	IsCritical           *bool                 `json:"is_critical"`
	MaintenanceAlert     *bool                 `json:"maintenance_alert"`
	AlertMessage         *string               `json:"alert_message"`
	ThresholdsUsed       *xmodelThresholdsWire `json:"thresholds_used"`
}

func validateInferenceSnapshot(scooterID string, readings []Telemetry) error {
	if len(readings) < minimumInferenceHistory {
		return fmt.Errorf("need at least %d readings, got %d", minimumInferenceHistory, len(readings))
	}
	for i, reading := range readings {
		if reading.ScooterID != scooterID || !validModelReading(reading) {
			return fmt.Errorf("reading %d is incomplete or invalid", i)
		}
		if i > 0 && !reading.ModelTimestamp.After(*readings[i-1].ModelTimestamp) {
			return fmt.Errorf("model timestamps are not strictly chronological")
		}
	}
	return nil
}

func (s *InferenceScheduler) predictWithRetries(
	ctx context.Context,
	scooterID string,
	readings []Telemetry,
) (PredictionResult, error) {
	requestBody := xmodelPredictRequest{
		VehicleID: scooterID,
		Readings:  make([]xmodelReading, len(readings)),
	}
	for i, reading := range readings {
		requestBody.Readings[i] = xmodelReading{
			Timestamp:          *reading.ModelTimestamp,
			MotorTemperature:   *reading.MotorTemperature,
			BatteryTemperature: *reading.BatteryTemperature,
			MotorVibration:     *reading.MotorVibration,
			SoH:                *reading.SoH,
			PowerConsumption:   *reading.PowerConsumption,
			LoadWeight:         *reading.LoadWeight,
			MotorTorque:        *reading.MotorTorque,
			BrakePadWear:       *reading.BrakePadWear,
		}
	}
	body, err := json.Marshal(requestBody)
	if err != nil {
		return PredictionResult{}, fmt.Errorf("encode XModel request: %w", err)
	}

	for attempt := 1; attempt <= s.config.MaxAttempts; attempt++ {
		s.mu.Lock()
		s.metrics.Attempts++
		s.mu.Unlock()

		result, retryable, requestErr := s.requestPrediction(ctx, scooterID, body)
		if requestErr == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			return PredictionResult{}, ctx.Err()
		}
		if !retryable || attempt == s.config.MaxAttempts {
			return PredictionResult{}, requestErr
		}

		s.mu.Lock()
		s.metrics.Retries++
		s.mu.Unlock()
		if err := waitInferenceBackoff(ctx, s.config, scooterID, attempt); err != nil {
			return PredictionResult{}, err
		}
	}
	return PredictionResult{}, errors.New("XModel inference exhausted attempts")
}

func (s *InferenceScheduler) requestPrediction(
	ctx context.Context,
	scooterID string,
	body []byte,
) (PredictionResult, bool, error) {
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		s.config.Endpoint,
		bytes.NewReader(body),
	)
	if err != nil {
		return PredictionResult{}, false, fmt.Errorf("create XModel request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if s.config.Token != "" {
		request.Header.Set("Authorization", "Bearer "+s.config.Token)
	}

	response, err := s.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return PredictionResult{}, false, ctx.Err()
		}
		return PredictionResult{}, true, fmt.Errorf(
			"execute XModel request: %w",
			withoutRequestURL(err),
		)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusTooManyRequests ||
		response.StatusCode >= http.StatusInternalServerError {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return PredictionResult{}, true, fmt.Errorf("XModel returned %s", response.Status)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return PredictionResult{}, false, fmt.Errorf("XModel returned %s", response.Status)
	}

	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return PredictionResult{}, true, fmt.Errorf("read XModel response: %w", err)
	}
	result, err := decodePredictionResponse(responseBody, scooterID)
	if err != nil {
		return PredictionResult{}, false, err
	}
	return result, false, nil
}

func decodePredictionResponse(body []byte, scooterID string) (PredictionResult, error) {
	var wire xmodelPredictionWire
	if err := json.Unmarshal(body, &wire); err != nil {
		return PredictionResult{}, fmt.Errorf("decode XModel response: %w", err)
	}
	if wire.VehicleID == nil ||
		wire.RULPredictedHours == nil ||
		wire.RULConservativeHours == nil ||
		wire.FailureProbability == nil ||
		wire.IsCritical == nil ||
		wire.MaintenanceAlert == nil ||
		wire.AlertMessage == nil ||
		wire.ThresholdsUsed == nil ||
		wire.ThresholdsUsed.CriticalRULHours == nil ||
		wire.ThresholdsUsed.Classifier == nil ||
		wire.ThresholdsUsed.SafetyMargin == nil {
		return PredictionResult{}, errors.New("XModel response is missing required fields")
	}
	if *wire.VehicleID != scooterID {
		return PredictionResult{}, fmt.Errorf("XModel response vehicle_id %q does not match request", *wire.VehicleID)
	}

	numericValues := []float64{
		*wire.RULPredictedHours,
		*wire.RULConservativeHours,
		*wire.FailureProbability,
		*wire.ThresholdsUsed.CriticalRULHours,
		*wire.ThresholdsUsed.Classifier,
		*wire.ThresholdsUsed.SafetyMargin,
	}
	for _, value := range numericValues {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return PredictionResult{}, errors.New("XModel response contains a non-finite number")
		}
	}
	if *wire.RULPredictedHours < 0 ||
		*wire.RULConservativeHours < 0 ||
		*wire.FailureProbability < 0 ||
		*wire.FailureProbability > 1 {
		return PredictionResult{}, errors.New("XModel response contains values outside valid ranges")
	}

	return PredictionResult{
		VehicleID:            *wire.VehicleID,
		RULPredictedHours:    *wire.RULPredictedHours,
		RULConservativeHours: *wire.RULConservativeHours,
		FailureProbability:   *wire.FailureProbability,
		IsCritical:           *wire.IsCritical,
		MaintenanceAlert:     *wire.MaintenanceAlert,
		AlertMessage:         *wire.AlertMessage,
		ThresholdsUsed: PredictionThresholds{
			CriticalRULHours: *wire.ThresholdsUsed.CriticalRULHours,
			Classifier:       *wire.ThresholdsUsed.Classifier,
			SafetyMargin:     *wire.ThresholdsUsed.SafetyMargin,
		},
	}, nil
}

func waitInferenceBackoff(
	ctx context.Context,
	config InferenceConfig,
	scooterID string,
	attempt int,
) error {
	delay := config.InitialBackoff
	for i := 1; i < attempt && delay < config.MaxBackoff; i++ {
		if delay > config.MaxBackoff/2 {
			delay = config.MaxBackoff
			break
		}
		delay *= 2
	}
	if delay > config.MaxBackoff {
		delay = config.MaxBackoff
	}
	if delay > 0 {
		hash := uint32(2166136261)
		for _, character := range scooterID {
			hash = (hash ^ uint32(character)) * 16777619
		}
		hash = (hash ^ uint32(attempt)) * 16777619
		delay = delay/2 + time.Duration(hash%5000)*delay/10000
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func validateOptionalModelTelemetry(t Telemetry) error {
	measurements := []struct {
		name  string
		value *float64
		min   float64
		max   float64
	}{
		{"Motor_Temperature", t.MotorTemperature, 33.86, 82.30},
		{"Battery_Temperature", t.BatteryTemperature, 26.70, 48.99},
		{"Motor_Vibration", t.MotorVibration, 0.00, 1.7999},
		{"SoH", t.SoH, 0.6806, 1.00},
		{"Power_Consumption", t.PowerConsumption, 63.65, 241.92},
		{"Load_Weight", t.LoadWeight, 500, 1499},
		{"Motor_Torque", t.MotorTorque, 77.19, 334.98},
		{"Brake_Pad_Wear", t.BrakePadWear, 0.5213, 0.9776},
	}
	for _, measurement := range measurements {
		if measurement.value == nil {
			continue
		}
		value := *measurement.value
		if math.IsNaN(value) ||
			math.IsInf(value, 0) ||
			value < measurement.min ||
			value > measurement.max {
			return fmt.Errorf(
				"invalid %s: %v (valid range %.4f to %.4f)",
				measurement.name,
				value,
				measurement.min,
				measurement.max,
			)
		}
	}
	if t.ModelTimestamp != nil && t.ModelTimestamp.IsZero() {
		return errors.New("model_timestamp must be non-zero")
	}
	return nil
}

func validModelReading(t Telemetry) bool {
	if strings.TrimSpace(t.ScooterID) == "" ||
		t.Timestamp.IsZero() ||
		t.ModelTimestamp == nil ||
		t.ModelTimestamp.IsZero() ||
		t.MotorTemperature == nil ||
		t.BatteryTemperature == nil ||
		t.MotorVibration == nil ||
		t.SoH == nil ||
		t.PowerConsumption == nil ||
		t.LoadWeight == nil ||
		t.MotorTorque == nil ||
		t.BrakePadWear == nil {
		return false
	}
	return validateOptionalModelTelemetry(t) == nil
}

func cloneTelemetry(t Telemetry) Telemetry {
	cloneFloat := func(value *float64) *float64 {
		if value == nil {
			return nil
		}
		copy := *value
		return &copy
	}
	if t.ModelTimestamp != nil {
		copy := *t.ModelTimestamp
		t.ModelTimestamp = &copy
	}
	if t.DataSource != nil {
		copy := *t.DataSource
		t.DataSource = &copy
	}
	t.MotorTemperature = cloneFloat(t.MotorTemperature)
	t.BatteryTemperature = cloneFloat(t.BatteryTemperature)
	t.MotorVibration = cloneFloat(t.MotorVibration)
	t.SoH = cloneFloat(t.SoH)
	t.PowerConsumption = cloneFloat(t.PowerConsumption)
	t.LoadWeight = cloneFloat(t.LoadWeight)
	t.MotorTorque = cloneFloat(t.MotorTorque)
	t.BrakePadWear = cloneFloat(t.BrakePadWear)
	return t
}
