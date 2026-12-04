export const PREDICTION_EVENT_TYPE = "xmodel.prediction";
export const PREDICTION_EVENT_SCHEMA_VERSION = 1;
export const PREDICTION_STALE_AFTER_MS = 5 * 60 * 1000;
export const MAINTENANCE_ALERT_EVENT_TYPE = "xmodel.maintenance_alert";
export const MAINTENANCE_ALERT_EVENT_SCHEMA_VERSION = 1;
export const MAINTENANCE_ALERT_STATES = [
  "NORMAL",
  "WARNING",
  "CRITICAL",
  "RECOVERED",
];
const VALID_MAINTENANCE_ALERT_TRANSITIONS = new Set([
  "NORMAL->WARNING",
  "NORMAL->CRITICAL",
  "WARNING->CRITICAL",
  "WARNING->RECOVERED",
  "CRITICAL->WARNING",
  "CRITICAL->RECOVERED",
  "RECOVERED->NORMAL",
  "RECOVERED->WARNING",
  "RECOVERED->CRITICAL",
]);

const REQUIRED_THRESHOLDS = [
  "critical_rul_h",
  "cls_threshold",
  "safety_margin_h",
];

function isRecord(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function requireFiniteNumber(record, key, eventName = "Prediction") {
  if (typeof record[key] !== "number" || !Number.isFinite(record[key])) {
    throw new Error(`${eventName} field ${key} must be a finite number.`);
  }
  return record[key];
}

export function normalizeEventTimestamp(value, key, eventName = "Event") {
  const parts =
    typeof value === "string" &&
    value.match(
      /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(Z|([+-])(\d{2}):(\d{2}))$/i
    );
  if (!parts) {
    throw new Error(`${eventName} field ${key} must be an ISO timestamp.`);
  }

  const [, yearText, monthText, dayText, hourText, minuteText, secondText, , , zoneHourText, zoneMinuteText] =
    parts;
  const year = Number(yearText);
  const month = Number(monthText);
  const day = Number(dayText);
  const hour = Number(hourText);
  const minute = Number(minuteText);
  const second = Number(secondText);
  const leapYear = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const monthDays = [
    31,
    leapYear ? 29 : 28,
    31,
    30,
    31,
    30,
    31,
    31,
    30,
    31,
    30,
    31,
  ];
  const zoneHour = zoneHourText === undefined ? 0 : Number(zoneHourText);
  const zoneMinute =
    zoneMinuteText === undefined ? 0 : Number(zoneMinuteText);
  if (
    month < 1 ||
    month > 12 ||
    day < 1 ||
    day > monthDays[month - 1] ||
    hour > 23 ||
    minute > 59 ||
    second > 59 ||
    zoneHour > 23 ||
    zoneMinute > 59
  ) {
    throw new Error(`${eventName} field ${key} must be a valid ISO timestamp.`);
  }

  const timestamp = Date.parse(value);
  if (!Number.isFinite(timestamp) || timestamp === 0) {
    throw new Error(`${eventName} field ${key} must be a valid non-zero timestamp.`);
  }
  return new Date(timestamp).toISOString();
}

// telemetry_timestamp is the actual event time of the newest reading used for
// inference. It is absent on events emitted before it was propagated.
function normalizeOptionalEventTimestamp(value, key, eventName) {
  if (value === undefined || value === null) return null;
  return normalizeEventTimestamp(value, key, eventName);
}

export function formatEventTime(value) {
  const timestamp = value ? Date.parse(value) : NaN;
  if (!Number.isFinite(timestamp)) return "Unavailable";
  return new Date(timestamp).toLocaleString();
}

// Model time is the simulator's accelerated virtual clock used for XModel
// features; it is shown only as simulation progress, never as event time.
export function eventTimeReadings(event) {
  return [
    {
      label: "Telemetry event time",
      value: formatEventTime(event.telemetry_timestamp),
    },
    {
      label: "Simulation progress (virtual clock)",
      value: formatEventTime(event.model_timestamp),
    },
  ];
}

export function parsePredictionEvent(value) {
  if (!isRecord(value)) {
    throw new Error("Prediction event must be an object.");
  }
  if (value.event_type !== PREDICTION_EVENT_TYPE) {
    throw new Error("Unsupported WebSocket event type.");
  }
  if (value.schema_version !== PREDICTION_EVENT_SCHEMA_VERSION) {
    throw new Error("Unsupported prediction event schema version.");
  }
  if (typeof value.vehicle_id !== "string" || !value.vehicle_id.trim()) {
    throw new Error("Prediction event requires a vehicle_id.");
  }
  if (typeof value.is_critical !== "boolean") {
    throw new Error("Prediction field is_critical must be a boolean.");
  }
  if (!isRecord(value.thresholds_used)) {
    throw new Error("Prediction event requires thresholds_used.");
  }

  const thresholds = {};
  for (const key of REQUIRED_THRESHOLDS) {
    thresholds[key] = requireFiniteNumber(value.thresholds_used, key);
  }

  return {
    event_type: PREDICTION_EVENT_TYPE,
    schema_version: PREDICTION_EVENT_SCHEMA_VERSION,
    vehicle_id: value.vehicle_id,
    rul_predicted_hours: requireFiniteNumber(value, "rul_predicted_hours"),
    rul_conservative_hours: requireFiniteNumber(value, "rul_conservative_hours"),
    failure_probability: requireFiniteNumber(value, "failure_probability"),
    is_critical: value.is_critical,
    thresholds_used: thresholds,
    model_timestamp: normalizeEventTimestamp(
      value.model_timestamp,
      "model_timestamp",
      "Prediction"
    ),
    telemetry_timestamp: normalizeOptionalEventTimestamp(
      value.telemetry_timestamp,
      "telemetry_timestamp",
      "Prediction"
    ),
    inference_completed_at: normalizeEventTimestamp(
      value.inference_completed_at,
      "inference_completed_at",
      "Prediction"
    ),
  };
}

export function parseMaintenanceAlertEvent(value) {
  if (!isRecord(value)) {
    throw new Error("Maintenance alert event must be an object.");
  }
  if (value.event_type !== MAINTENANCE_ALERT_EVENT_TYPE) {
    throw new Error("Unsupported WebSocket event type.");
  }
  if (value.schema_version !== MAINTENANCE_ALERT_EVENT_SCHEMA_VERSION) {
    throw new Error("Unsupported maintenance alert schema version.");
  }
  if (typeof value.vehicle_id !== "string" || !value.vehicle_id.trim()) {
    throw new Error("Maintenance alert event requires a vehicle_id.");
  }
  if (typeof value.alert_id !== "string" || !value.alert_id.trim()) {
    throw new Error("Maintenance alert event requires an alert_id.");
  }
  if (
    !MAINTENANCE_ALERT_STATES.includes(value.previous_state) ||
    !MAINTENANCE_ALERT_STATES.includes(value.current_state) ||
    !VALID_MAINTENANCE_ALERT_TRANSITIONS.has(
      `${value.previous_state}->${value.current_state}`
    )
  ) {
    throw new Error("Maintenance alert transition states are invalid.");
  }

  const failureProbability = requireFiniteNumber(
    value,
    "failure_probability",
    "Maintenance alert"
  );
  const rulPredictedHours = requireFiniteNumber(
    value,
    "rul_predicted_hours",
    "Maintenance alert"
  );
  const rulConservativeHours = requireFiniteNumber(
    value,
    "rul_conservative_hours",
    "Maintenance alert"
  );
  if (
    failureProbability < 0 ||
    failureProbability > 1 ||
    rulPredictedHours < 0 ||
    rulConservativeHours < 0
  ) {
    throw new Error("Maintenance alert values are outside valid ranges.");
  }

  return {
    event_type: MAINTENANCE_ALERT_EVENT_TYPE,
    schema_version: MAINTENANCE_ALERT_EVENT_SCHEMA_VERSION,
    vehicle_id: value.vehicle_id,
    alert_id: value.alert_id,
    previous_state: value.previous_state,
    current_state: value.current_state,
    failure_probability: failureProbability,
    rul_predicted_hours: rulPredictedHours,
    rul_conservative_hours: rulConservativeHours,
    model_timestamp: normalizeEventTimestamp(
      value.model_timestamp,
      "model_timestamp",
      "Maintenance alert"
    ),
    telemetry_timestamp: normalizeOptionalEventTimestamp(
      value.telemetry_timestamp,
      "telemetry_timestamp",
      "Maintenance alert"
    ),
    inference_completed_at: normalizeEventTimestamp(
      value.inference_completed_at,
      "inference_completed_at",
      "Maintenance alert"
    ),
    transition_timestamp: normalizeEventTimestamp(
      value.transition_timestamp,
      "transition_timestamp",
      "Maintenance alert"
    ),
  };
}

export function parseWebSocketMessage(rawData) {
  const payload = JSON.parse(rawData);
  if (!isRecord(payload)) {
    throw new Error("WebSocket message must be an object.");
  }

  if (payload.event_type === PREDICTION_EVENT_TYPE) {
    return {
      kind: "prediction",
      prediction: parsePredictionEvent(payload),
    };
  }
  if (payload.event_type === MAINTENANCE_ALERT_EVENT_TYPE) {
    return {
      kind: "maintenance-alert",
      alert: parseMaintenanceAlertEvent(payload),
    };
  }
  if (Object.hasOwn(payload, "event_type")) {
    throw new Error("Unsupported WebSocket event type.");
  }

  return { kind: "telemetry", telemetry: payload };
}

export function upsertPrediction(
  predictions,
  prediction,
  connectionGeneration = 0
) {
  const previous = predictions[prediction.vehicle_id];
  if (previous) {
    const incomingModelTime = Date.parse(prediction.model_timestamp);
    const previousModelTime = Date.parse(previous.model_timestamp);
    if (incomingModelTime < previousModelTime) return predictions;
    if (incomingModelTime === previousModelTime) {
      if (previous.connection_generation === connectionGeneration) {
        return predictions;
      }
      return {
        ...predictions,
        [prediction.vehicle_id]: {
          ...previous,
          connection_generation: connectionGeneration,
        },
      };
    }
  }

  return {
    ...predictions,
    [prediction.vehicle_id]: {
      ...prediction,
      connection_generation: connectionGeneration,
    },
  };
}

export function predictionAvailability(
  prediction,
  connected,
  now,
  connectionGeneration = 0
) {
  if (!connected) return "unavailable";
  if (!prediction) return "none";
  if ((prediction.connection_generation ?? 0) !== connectionGeneration) {
    return "unavailable";
  }

  const completedAt = Date.parse(prediction.inference_completed_at);
  if (
    !Number.isFinite(completedAt) ||
    now - completedAt > PREDICTION_STALE_AFTER_MS
  ) {
    return "stale";
  }
  return "available";
}

export function isPredictionStale(prediction, now) {
  const completedAt = Date.parse(prediction.inference_completed_at);
  return (
    !Number.isFinite(completedAt) ||
    now - completedAt > PREDICTION_STALE_AFTER_MS
  );
}

export function upsertMaintenanceAlert(
  alerts,
  alert,
  connectionGeneration = 0
) {
  const previous = alerts[alert.vehicle_id];
  if (
    previous &&
    Date.parse(alert.model_timestamp) <= Date.parse(previous.model_timestamp)
  ) {
    return alerts;
  }

  return {
    ...alerts,
    [alert.vehicle_id]: {
      ...alert,
      connection_generation: connectionGeneration,
    },
  };
}

export function maintenanceAlertAvailability(
  alert,
  connected,
  connectionGeneration = 0
) {
  if (!alert) return "none";
  if (!connected) return "unavailable";
  if (alert.connection_generation !== connectionGeneration) return "stale";
  return "current";
}
