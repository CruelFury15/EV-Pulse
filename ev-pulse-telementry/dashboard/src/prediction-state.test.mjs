import assert from "node:assert/strict";
import test from "node:test";
import {
  eventTimeReadings,
  formatEventTime,
  isPredictionStale,
  parsePredictionEvent,
  parseWebSocketMessage,
  predictionAvailability,
  PREDICTION_EVENT_TYPE,
  PREDICTION_STALE_AFTER_MS,
  upsertPrediction,
} from "./prediction-state.mjs";

const now = Date.parse("2026-12-02T13:30:00.000Z");

function event(overrides = {}) {
  return {
    event_type: PREDICTION_EVENT_TYPE,
    schema_version: 1,
    vehicle_id: "SC-001",
    rul_predicted_hours: 120.5,
    rul_conservative_hours: 96.25,
    failure_probability: 0.72,
    is_critical: true,
    thresholds_used: {
      critical_rul_h: 24,
      cls_threshold: 0.6,
      safety_margin_h: 24,
    },
    model_timestamp: "2028-06-07T08:09:00Z",
    telemetry_timestamp: "2026-12-02T13:29:28Z",
    inference_completed_at: "2026-12-02T13:29:30Z",
    ...overrides,
  };
}

test("parses a valid prediction event for presentation", () => {
  const prediction = parsePredictionEvent(event());

  assert.equal(prediction.vehicle_id, "SC-001");
  assert.equal(prediction.rul_predicted_hours, 120.5);
  assert.equal(prediction.failure_probability, 0.72);
  assert.equal(prediction.is_critical, true);
  assert.equal(prediction.model_timestamp, "2028-06-07T08:09:00.000Z");
  assert.equal(
    prediction.inference_completed_at,
    "2026-12-02T13:29:30.000Z"
  );
  assert.equal(predictionAvailability(prediction, true, now), "available");
});

test("rejects unsupported, incomplete, non-finite, and invalid timestamp events", () => {
  const invalidEvents = [
    event({ event_type: "xmodel.other" }),
    event({ schema_version: 2 }),
    event({ vehicle_id: " " }),
    event({ rul_predicted_hours: Infinity }),
    event({ failure_probability: NaN }),
    event({ thresholds_used: { critical_rul_h: 24 } }),
    event({ model_timestamp: "not-a-timestamp" }),
    event({ model_timestamp: "2026-02-30T12:00:00Z" }),
    event({ inference_completed_at: "1970-01-01T00:00:00Z" }),
  ];

  for (const invalid of invalidEvents) {
    assert.throws(() => parsePredictionEvent(invalid));
  }
  assert.throws(() => parseWebSocketMessage("{invalid json"));
});

test("duplicate predictions are idempotent and older model times are ignored", () => {
  const first = parsePredictionEvent(event());
  const state = upsertPrediction({}, first);
  const duplicate = parsePredictionEvent(event({ failure_probability: 0.2 }));
  const duplicateState = upsertPrediction(state, duplicate);
  const older = parsePredictionEvent(
    event({ model_timestamp: "2028-06-07T07:54:00Z" })
  );

  assert.equal(duplicateState, state);
  assert.equal(upsertPrediction(state, older), state);
  assert.equal(state["SC-001"].failure_probability, 0.72);
});

test("predictions remain independent by vehicle", () => {
  const first = parsePredictionEvent(event());
  const second = parsePredictionEvent(event({ vehicle_id: "SC-002" }));
  const state = upsertPrediction(upsertPrediction({}, first), second);

  assert.deepEqual(Object.keys(state).sort(), ["SC-001", "SC-002"]);
  assert.notEqual(state["SC-001"], state["SC-002"]);
});

test("staleness uses actual inference completion time, not model time", () => {
  const recentCompletion = parsePredictionEvent(
    event({ model_timestamp: "2020-01-01T00:00:00Z" })
  );
  const oldCompletion = parsePredictionEvent(
    event({
      model_timestamp: "2040-01-01T00:00:00Z",
      inference_completed_at: new Date(
        now - PREDICTION_STALE_AFTER_MS - 1
      ).toISOString(),
    })
  );

  assert.equal(isPredictionStale(recentCompletion, now), false);
  assert.equal(isPredictionStale(oldCompletion, now), true);
  assert.equal(predictionAvailability(oldCompletion, true, now), "stale");
});

test("reconnection does not mark a cached prediction fresh before a new event", () => {
  const prediction = parsePredictionEvent(event());
  const firstConnection = upsertPrediction({}, prediction, 1);
  const cachedPrediction = firstConnection["SC-001"];

  assert.equal(
    predictionAvailability(cachedPrediction, false, now, 1),
    "unavailable"
  );
  assert.equal(
    predictionAvailability(cachedPrediction, true, now, 2),
    "unavailable"
  );

  const refreshed = upsertPrediction(firstConnection, prediction, 2);
  assert.equal(
    predictionAvailability(refreshed["SC-001"], true, now, 2),
    "available"
  );
  assert.equal(refreshed["SC-001"].failure_probability, 0.72);
});

test("legacy telemetry messages remain classified and unchanged", () => {
  const telemetry = {
    scooter_id: "SC-001",
    timestamp: "2026-12-02T13:30:00Z",
    battery_temp_c: 34.1,
  };
  const parsed = parseWebSocketMessage(JSON.stringify(telemetry));

  assert.equal(parsed.kind, "telemetry");
  assert.deepEqual(parsed.telemetry, telemetry);
});

test("prediction events keep actual telemetry time separate from model time", () => {
  const parsed = parsePredictionEvent(event());
  assert.equal(parsed.telemetry_timestamp, "2026-12-02T13:29:28.000Z");
  assert.equal(parsed.model_timestamp, "2028-06-07T08:09:00.000Z");
  assert.equal(parsed.inference_completed_at, "2026-12-02T13:29:30.000Z");

  const legacy = event();
  delete legacy.telemetry_timestamp;
  assert.equal(parsePredictionEvent(legacy).telemetry_timestamp, null);
  assert.equal(
    parsePredictionEvent(event({ telemetry_timestamp: null }))
      .telemetry_timestamp,
    null
  );
  assert.throws(() =>
    parsePredictionEvent(event({ telemetry_timestamp: "not-a-time" }))
  );
});

test("prediction card shows telemetry event time, never model time as event time", () => {
  const parsed = parsePredictionEvent(event());
  const [eventTime, simulation] = eventTimeReadings(parsed);

  assert.equal(eventTime.label, "Telemetry event time");
  assert.equal(
    eventTime.value,
    new Date("2026-12-02T13:29:28Z").toLocaleString()
  );
  assert.equal(simulation.label, "Simulation progress (virtual clock)");
  assert.equal(
    simulation.value,
    new Date("2028-06-07T08:09:00Z").toLocaleString()
  );

  const legacy = event();
  delete legacy.telemetry_timestamp;
  const [legacyEventTime] = eventTimeReadings(parsePredictionEvent(legacy));
  assert.equal(legacyEventTime.value, "Unavailable");
  assert.equal(formatEventTime(undefined), "Unavailable");
});
