import assert from "node:assert/strict";
import test from "node:test";
import {
  eventTimeReadings,
  MAINTENANCE_ALERT_EVENT_TYPE,
  maintenanceAlertAvailability,
  parseMaintenanceAlertEvent,
  parseWebSocketMessage,
  upsertMaintenanceAlert,
} from "./prediction-state.mjs";

function event(overrides = {}) {
  return {
    event_type: MAINTENANCE_ALERT_EVENT_TYPE,
    schema_version: 1,
    vehicle_id: "SC-001",
    alert_id: "alert-001",
    previous_state: "NORMAL",
    current_state: "WARNING",
    failure_probability: 0.7,
    rul_predicted_hours: 72.5,
    rul_conservative_hours: 60,
    model_timestamp: "2028-06-07T08:15:00Z",
    telemetry_timestamp: "2026-12-02T13:29:28Z",
    inference_completed_at: "2026-12-02T13:29:30Z",
    transition_timestamp: "2026-12-02T13:29:30Z",
    ...overrides,
  };
}

test("parses backend-emitted maintenance alert transitions covering all states", () => {
  const parsed = parseMaintenanceAlertEvent(event());
  assert.equal(parsed.current_state, "WARNING");
  assert.equal(parsed.failure_probability, 0.7);
  assert.equal(parsed.rul_predicted_hours, 72.5);
  assert.equal(parsed.rul_conservative_hours, 60);
  assert.equal(parsed.model_timestamp, "2028-06-07T08:15:00.000Z");
  assert.equal(parsed.transition_timestamp, "2026-12-02T13:29:30.000Z");
  assert.equal(
    parseWebSocketMessage(JSON.stringify(event())).kind,
    "maintenance-alert"
  );

  const transitions = [
    ["NORMAL", "WARNING"],
    ["NORMAL", "CRITICAL"],
    ["WARNING", "CRITICAL"],
    ["WARNING", "RECOVERED"],
    ["CRITICAL", "WARNING"],
    ["CRITICAL", "RECOVERED"],
    ["RECOVERED", "NORMAL"],
    ["RECOVERED", "WARNING"],
    ["RECOVERED", "CRITICAL"],
  ];
  for (const [previousState, currentState] of transitions) {
    assert.equal(
      parseMaintenanceAlertEvent(
        event({
          previous_state: previousState,
          current_state: currentState,
        })
      ).current_state,
      currentState
    );
  }
});

test("rejects malformed, unsupported, non-finite, and invalid alert events", () => {
  const invalidEvents = [
    event({ event_type: "xmodel.unknown" }),
    event({ schema_version: 2 }),
    event({ vehicle_id: " " }),
    event({ alert_id: "" }),
    event({ previous_state: "NORMAL", current_state: "UNKNOWN" }),
    event({ previous_state: "WARNING", current_state: "WARNING" }),
    event({ previous_state: "NORMAL", current_state: "RECOVERED" }),
    event({ previous_state: "WARNING", current_state: "NORMAL" }),
    event({ failure_probability: Infinity }),
    event({ failure_probability: 1.01 }),
    event({ rul_predicted_hours: -1 }),
    event({ model_timestamp: "2026-02-30T12:00:00Z" }),
    event({ transition_timestamp: "1970-01-01T00:00:00Z" }),
  ];

  for (const invalid of invalidEvents) {
    assert.throws(() => parseMaintenanceAlertEvent(invalid));
    assert.throws(() => parseWebSocketMessage(JSON.stringify(invalid)));
  }
});

test("deduplicates alert transitions and ignores out-of-order model times", () => {
  const first = parseMaintenanceAlertEvent(event());
  const state = upsertMaintenanceAlert({}, first, 3);
  const duplicate = parseMaintenanceAlertEvent(
    event({ failure_probability: 0.9 })
  );
  const older = parseMaintenanceAlertEvent(
    event({ model_timestamp: "2028-06-07T08:00:00Z" })
  );

  assert.equal(upsertMaintenanceAlert(state, duplicate, 3), state);
  assert.equal(upsertMaintenanceAlert(state, older, 3), state);
  assert.equal(state["SC-001"].failure_probability, 0.7);
});

test("keeps per-vehicle alert state independent", () => {
  const first = parseMaintenanceAlertEvent(event());
  const second = parseMaintenanceAlertEvent(
    event({
      vehicle_id: "SC-002",
      alert_id: "alert-002",
      current_state: "CRITICAL",
    })
  );
  const state = upsertMaintenanceAlert(
    upsertMaintenanceAlert({}, first, 1),
    second,
    1
  );

  assert.deepEqual(Object.keys(state).sort(), ["SC-001", "SC-002"]);
  assert.equal(state["SC-001"].current_state, "WARNING");
  assert.equal(state["SC-002"].current_state, "CRITICAL");
});

test("retains last known alert on disconnect and marks it unconfirmed after reconnect", () => {
  const critical = parseMaintenanceAlertEvent(
    event({ current_state: "CRITICAL" })
  );
  const state = upsertMaintenanceAlert({}, critical, 4);
  const cached = state["SC-001"];

  assert.equal(maintenanceAlertAvailability(cached, false, 4), "unavailable");
  assert.equal(maintenanceAlertAvailability(cached, true, 5), "stale");
  assert.equal(cached.current_state, "CRITICAL");

  const recovered = parseMaintenanceAlertEvent(
    event({
      previous_state: "CRITICAL",
      current_state: "RECOVERED",
      model_timestamp: "2028-06-07T08:30:00Z",
    })
  );
  const refreshed = upsertMaintenanceAlert(state, recovered, 5);
  assert.equal(
    maintenanceAlertAvailability(refreshed["SC-001"], true, 5),
    "current"
  );
  assert.equal(refreshed["SC-001"].current_state, "RECOVERED");
});

test("prediction messages do not mutate independent maintenance alert state", () => {
  const critical = parseMaintenanceAlertEvent(
    event({ current_state: "CRITICAL" })
  );
  const state = upsertMaintenanceAlert({}, critical, 1);
  const predictionMessage = {
    event_type: "xmodel.prediction",
    schema_version: 1,
    vehicle_id: "SC-001",
    rul_predicted_hours: 96,
    rul_conservative_hours: 80,
    failure_probability: 0.4,
    is_critical: false,
    thresholds_used: {
      critical_rul_h: 24,
      cls_threshold: 0.6,
      safety_margin_h: 24,
    },
    model_timestamp: "2028-06-07T08:15:00Z",
    inference_completed_at: "2026-12-02T13:29:30Z",
  };

  assert.equal(
    parseWebSocketMessage(JSON.stringify(predictionMessage)).kind,
    "prediction"
  );
  assert.equal(state["SC-001"].current_state, "CRITICAL");
});

test("maintenance alert card shows telemetry event time separately from model time", () => {
  const parsed = parseMaintenanceAlertEvent(event());
  assert.equal(parsed.telemetry_timestamp, "2026-12-02T13:29:28.000Z");
  assert.equal(parsed.model_timestamp, "2028-06-07T08:15:00.000Z");

  const [eventTime, simulation] = eventTimeReadings(parsed);
  assert.equal(eventTime.label, "Telemetry event time");
  assert.equal(
    eventTime.value,
    new Date("2026-12-02T13:29:28Z").toLocaleString()
  );
  assert.equal(simulation.label, "Simulation progress (virtual clock)");

  const legacy = event();
  delete legacy.telemetry_timestamp;
  const parsedLegacy = parseMaintenanceAlertEvent(legacy);
  assert.equal(parsedLegacy.telemetry_timestamp, null);
  assert.equal(eventTimeReadings(parsedLegacy)[0].value, "Unavailable");
});
