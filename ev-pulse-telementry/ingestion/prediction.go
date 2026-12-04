package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const predictionMeasurement = "xmodel_predictions"

type PredictionWriter interface {
	WritePrediction(context.Context, PredictionResult) (bool, error)
}

const (
	PredictionEventType          = "xmodel.prediction"
	PredictionEventSchemaVersion = 1
)

type PredictionEvent struct {
	EventType            string               `json:"event_type"`
	SchemaVersion        int                  `json:"schema_version"`
	VehicleID            string               `json:"vehicle_id"`
	RULPredictedHours    float64              `json:"rul_predicted_hours"`
	RULConservativeHours float64              `json:"rul_conservative_hours"`
	FailureProbability   float64              `json:"failure_probability"`
	IsCritical           bool                 `json:"is_critical"`
	ThresholdsUsed       PredictionThresholds `json:"thresholds_used"`
	ModelTimestamp       time.Time            `json:"model_timestamp"`
	TelemetryTimestamp   *time.Time           `json:"telemetry_timestamp,omitempty"`
	InferenceCompletedAt time.Time            `json:"inference_completed_at"`
}

func newPredictionEvent(result PredictionResult) PredictionEvent {
	return PredictionEvent{
		EventType:            PredictionEventType,
		SchemaVersion:        PredictionEventSchemaVersion,
		VehicleID:            result.VehicleID,
		RULPredictedHours:    result.RULPredictedHours,
		RULConservativeHours: result.RULConservativeHours,
		FailureProbability:   result.FailureProbability,
		IsCritical:           result.IsCritical,
		ThresholdsUsed:       result.ThresholdsUsed,
		ModelTimestamp:       result.ModelTimestamp,
		TelemetryTimestamp:   optionalTimestamp(result.TelemetryTimestamp),
		InferenceCompletedAt: result.InferenceCompletedAt,
	}
}

// optionalTimestamp omits unknown event times, such as alerts recovered from
// storage that predate telemetry_timestamp propagation.
func optionalTimestamp(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

type InfluxPredictionWriter struct {
	client   *http.Client
	endpoint string
	token    string
	writeMu  sync.Mutex
}

func NewInfluxPredictionWriter(
	client *http.Client,
	endpoint string,
	token string,
) *InfluxPredictionWriter {
	return &InfluxPredictionWriter{
		client:   client,
		endpoint: endpoint,
		token:    token,
	}
}

type PredictionPersistenceMetrics struct {
	Attempts      uint64
	Succeeded     uint64
	Failed        uint64
	TotalDuration time.Duration
}

type PredictionPersister struct {
	writer  PredictionWriter
	mu      sync.Mutex
	metrics PredictionPersistenceMetrics
}

func NewPredictionPersister(writer PredictionWriter) *PredictionPersister {
	return &PredictionPersister{writer: writer}
}

func (p *PredictionPersister) Persist(
	ctx context.Context,
	result PredictionResult,
) error {
	_, err := p.PersistWithOutcome(ctx, result)
	return err
}

func (p *PredictionPersister) PersistWithOutcome(
	ctx context.Context,
	result PredictionResult,
) (bool, error) {
	if p == nil {
		return false, errors.New("prediction persister is nil")
	}

	p.mu.Lock()
	p.metrics.Attempts++
	p.mu.Unlock()

	startedAt := time.Now()
	written := false
	var err error
	if err = validatePredictionResult(result); err != nil {
		err = fmt.Errorf("validate XModel prediction: %w", err)
	} else if p.writer == nil {
		err = errors.New("prediction writer is nil")
	} else {
		written, err = p.writer.WritePrediction(ctx, result)
	}
	duration := time.Since(startedAt)

	p.mu.Lock()
	p.metrics.TotalDuration += duration
	if err != nil {
		p.metrics.Failed++
	} else {
		p.metrics.Succeeded++
	}
	p.mu.Unlock()
	return written, err
}

func (p *PredictionPersister) Metrics() PredictionPersistenceMetrics {
	if p == nil {
		return PredictionPersistenceMetrics{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.metrics
}

func predictionLineProtocol(result PredictionResult) (string, error) {
	if err := validatePredictionResult(result); err != nil {
		return "", err
	}

	fields := []string{
		"rul_predicted_hours=" + strconv.FormatFloat(result.RULPredictedHours, 'f', -1, 64),
		"rul_conservative_hours=" + strconv.FormatFloat(result.RULConservativeHours, 'f', -1, 64),
		"failure_probability=" + strconv.FormatFloat(result.FailureProbability, 'f', -1, 64),
		"is_critical=" + strconv.FormatBool(result.IsCritical),
		"maintenance_alert=" + strconv.FormatBool(result.MaintenanceAlert),
		fmt.Sprintf(`alert_message="%s"`, escapeFieldString(result.AlertMessage)),
		"critical_rul_h=" + strconv.FormatFloat(result.ThresholdsUsed.CriticalRULHours, 'f', -1, 64),
		"cls_threshold=" + strconv.FormatFloat(result.ThresholdsUsed.Classifier, 'f', -1, 64),
		"safety_margin_h=" + strconv.FormatFloat(result.ThresholdsUsed.SafetyMargin, 'f', -1, 64),
		fmt.Sprintf(
			`inference_completed_at="%s"`,
			result.InferenceCompletedAt.UTC().Format(time.RFC3339Nano),
		),
	}

	return fmt.Sprintf(
		"%s,vehicle_id=%s %s %d",
		predictionMeasurement,
		escapeTag(result.VehicleID),
		strings.Join(fields, ","),
		result.ModelTimestamp.UnixNano(),
	), nil
}

// Influx point identity is measurement + tag set + timestamp. For predictions,
// that is xmodel_predictions + vehicle_id + ModelTimestamp.
func predictionExistsQuery(result PredictionResult) string {
	return fmt.Sprintf(
		"SELECT vehicle_id FROM %s WHERE vehicle_id = '%s' AND time = TIMESTAMP '%s' LIMIT 1",
		predictionMeasurement,
		escapeSQLString(result.VehicleID),
		result.ModelTimestamp.UTC().Format(time.RFC3339Nano),
	)
}

func isMissingPredictionTable(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}

	message := strings.ToLower(string(body))

	return strings.Contains(message, predictionMeasurement) &&
		(strings.Contains(message, "not found") ||
			strings.Contains(message, "does not exist"))
}

func escapeSQLString(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

func validatePredictionResult(result PredictionResult) error {
	if strings.TrimSpace(result.VehicleID) == "" {
		return errors.New("prediction vehicle_id is required")
	}
	if strings.IndexFunc(result.VehicleID, unicode.IsControl) >= 0 {
		return errors.New("prediction vehicle_id contains a control character")
	}
	if result.ScooterID != "" && result.ScooterID != result.VehicleID {
		return errors.New("prediction scooter_id does not match vehicle_id")
	}
	if result.ModelTimestamp.IsZero() {
		return errors.New("prediction model timestamp is required")
	}
	if result.InferenceCompletedAt.IsZero() {
		return errors.New("prediction inference completion timestamp is required")
	}
	if strings.IndexFunc(result.AlertMessage, unicode.IsControl) >= 0 {
		return errors.New("prediction alert_message contains a control character")
	}

	numericValues := []struct {
		name  string
		value float64
	}{
		{"rul_predicted_hours", result.RULPredictedHours},
		{"rul_conservative_hours", result.RULConservativeHours},
		{"failure_probability", result.FailureProbability},
		{"critical_rul_h", result.ThresholdsUsed.CriticalRULHours},
		{"cls_threshold", result.ThresholdsUsed.Classifier},
		{"safety_margin_h", result.ThresholdsUsed.SafetyMargin},
	}
	for _, field := range numericValues {
		if math.IsNaN(field.value) || math.IsInf(field.value, 0) {
			return fmt.Errorf("prediction %s must be finite", field.name)
		}
	}
	if result.RULPredictedHours < 0 ||
		result.RULConservativeHours < 0 ||
		result.FailureProbability < 0 ||
		result.FailureProbability > 1 {
		return errors.New("prediction contains values outside valid ranges")
	}
	return nil
}

func (w *InfluxPredictionWriter) WritePrediction(
	ctx context.Context,
	result PredictionResult,
) (bool, error) {
	if w == nil || w.client == nil {
		return false, errors.New("InfluxDB prediction writer requires an HTTP client")
	}
	if ctx == nil {
		return false, errors.New("InfluxDB prediction write requires a context")
	}
	if strings.TrimSpace(w.endpoint) == "" {
		return false, errors.New("InfluxDB prediction write endpoint is required")
	}

	line, err := predictionLineProtocol(result)
	if err != nil {
		return false, fmt.Errorf("validate XModel prediction: %w", err)
	}

	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	exists, err := w.predictionExists(ctx, result)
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
		return false, fmt.Errorf("create InfluxDB prediction request: %w", err)
	}
	request.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if w.token != "" {
		request.Header.Set("Authorization", "Bearer "+w.token)
	}

	response, err := w.client.Do(request)
	if err != nil {
		return false, fmt.Errorf(
			"execute InfluxDB prediction request: %w",
			withoutRequestURL(err),
		)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK ||
		response.StatusCode >= http.StatusMultipleChoices {
		return false, fmt.Errorf("InfluxDB prediction write returned %s", response.Status)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return false, fmt.Errorf("drain InfluxDB prediction response: %w", err)
	}
	return true, nil
}

func (w *InfluxPredictionWriter) predictionExists(
	ctx context.Context,
	result PredictionResult,
) (bool, error) {
	queryEndpoint, err := predictionQueryEndpoint(w.endpoint, predictionExistsQuery(result))
	if err != nil {
		return false, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, queryEndpoint, nil)
	if err != nil {
		return false, fmt.Errorf("create InfluxDB prediction idempotency query: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	if w.token != "" {
		request.Header.Set("Authorization", "Bearer "+w.token)
	}

	response, err := w.client.Do(request)
	if err != nil {
		return false, fmt.Errorf(
			"execute InfluxDB prediction idempotency query: %w",
			withoutRequestURL(err),
		)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK ||
		response.StatusCode >= http.StatusMultipleChoices {
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		if readErr != nil {
			return false, fmt.Errorf(
				"read InfluxDB prediction idempotency error response: %w",
				readErr,
			)
		}

		if isMissingPredictionTable(response.StatusCode, body) {
			return false, nil
		}

		return false, fmt.Errorf(
			"InfluxDB prediction idempotency query returned %s: %s",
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
		return false, fmt.Errorf("decode InfluxDB prediction idempotency query: %w", err)
	}
	if row.VehicleID != result.VehicleID {
		return false, fmt.Errorf(
			"InfluxDB prediction idempotency query returned unexpected vehicle_id %q",
			row.VehicleID,
		)
	}
	return true, nil
}

func predictionQueryEndpoint(writeEndpoint, query string) (string, error) {
	parsed, err := url.Parse(writeEndpoint)
	if err != nil {
		return "", fmt.Errorf("invalid InfluxDB prediction write endpoint: %w", err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("InfluxDB prediction write endpoint must be absolute")
	}
	if !strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/api/v3/write_lp") {
		return "", errors.New("InfluxDB prediction write endpoint must end in /api/v3/write_lp")
	}

	parsed.Path = strings.TrimSuffix(
		strings.TrimRight(parsed.Path, "/"),
		"/api/v3/write_lp",
	) + "/api/v3/query_sql"
	params := parsed.Query()
	params.Del("precision")
	params.Set("format", "jsonl")
	params.Set("q", query)
	parsed.RawQuery = params.Encode()
	return parsed.String(), nil
}
