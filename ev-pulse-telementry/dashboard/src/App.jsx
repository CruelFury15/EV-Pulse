import React, { useEffect, useMemo, useState } from "react";
import {
  Activity,
  AlertTriangle,
  BatteryCharging,
  Gauge,
  Radio,
  Thermometer,
  Wrench,
} from "lucide-react";
import Sparkline from "./components/Sparkline.jsx";

// --------------------------------------------------
// API CONFIGURATION
// --------------------------------------------------

const API_BASE = (
  import.meta.env.VITE_INGESTION_API || "http://localhost:8080"
).replace(/\/+$/, "");

function createWebSocketURL() {
  const url = new URL(API_BASE);
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  url.pathname = "/ws";
  url.search = "";
  url.hash = "";
  return url.toString();
}

const WS_URL = createWebSocketURL();

const STATUS_ORDER = {
  urgent: 0,
  warning: 1,
  nominal: 2,
};

// A scooter becomes stale when its latest measurement is older than 10 seconds.
const TELEMETRY_STALE_AFTER_MS = 10_000;
const FRESHNESS_CHECK_INTERVAL_MS = 1_000;

function formatTimeAgo(timestamp, now) {
  if (!timestamp) return "Unavailable";

  const readingTime = new Date(timestamp).getTime();

  if (!Number.isFinite(readingTime)) return "Unavailable";

  const elapsed = now - readingTime;

  if (elapsed < 0) return "Clock mismatch";

  const seconds = Math.floor(elapsed / 1000);

  if (seconds < 5) return "Just now";
  if (seconds < 60) return `${seconds} seconds ago`;

  const minutes = Math.floor(seconds / 60);

  if (minutes < 60) return `${minutes} minute${minutes === 1 ? "" : "s"} ago`;

  const hours = Math.floor(minutes / 60);

  if (hours < 24) return `${hours} hour${hours === 1 ? "" : "s"} ago`;

  const days = Math.floor(hours / 24);

  return `${days} day${days === 1 ? "" : "s"} ago`;
}

// --------------------------------------------------
// TELEMETRY UTILITIES
// --------------------------------------------------

function normalizeTelemetryResponse(payload) {
  // Go API may serialize the slice as { value: [...], Count: n }.
  const items = Array.isArray(payload) ? payload : payload?.value;
  if (!Array.isArray(items)) {
    throw new Error("Telemetry API returned an invalid response format.");
  }
  return items;
}

function upsertTelemetry(items, item) {
  if (!item?.scooter_id || !item?.timestamp) return items;

  const incomingTimestamp = Date.parse(item.timestamp);
  if (!Number.isFinite(incomingTimestamp)) return items;

  const byId = new Map(items.map((scooter) => [scooter.scooter_id, scooter]));
  const previous = byId.get(item.scooter_id);

  // Ignore duplicate or out-of-order measurements. This also prevents a
  // delayed HTTP snapshot from replacing a newer WebSocket measurement.
  if (previous) {
    const previousTimestamp = Date.parse(previous.timestamp);
    if (
      Number.isFinite(previousTimestamp) &&
      incomingTimestamp <= previousTimestamp
    ) {
      return items;
    }
  }

  const previousTempHistory = previous
    ? previous.temp_history ?? [previous.battery_temp_c]
    : [];
  const previousVoltageHistory = previous
    ? previous.voltage_history ?? [previous.battery_voltage]
    : [];

  const tempHistory = [
    ...previousTempHistory,
    item.battery_temp_c,
  ]
    .filter((value) => Number.isFinite(Number(value)))
    .map(Number)
    .slice(-18);

  const voltageHistory = [
    ...previousVoltageHistory,
    item.battery_voltage,
  ]
    .filter((value) => Number.isFinite(Number(value)))
    .map(Number)
    .slice(-18);

  byId.set(item.scooter_id, {
    ...previous,
    ...item,
    temp_history: tempHistory,
    voltage_history: voltageHistory,
  });

  return [...byId.values()].sort(
    (a, b) => (STATUS_ORDER[a.status] ?? 99) - (STATUS_ORDER[b.status] ?? 99)
  );
}

function statusLabel(status) {
  const labels = {
    nominal: "Normal",
    warning: "Warning",
    urgent: "Critical",
  };

  return labels[status] || "Unknown";
}


function isTelemetryFresh(scooter, now) {
  const timestamp = Date.parse(scooter.timestamp);
  const age = now - timestamp;
  if (scooter.data_state !== "live") return false;
  if (!Number.isFinite(timestamp)) return false;

  return age >= 0 && age <= TELEMETRY_STALE_AFTER_MS;
}
// --------------------------------------------------
// WEBSOCKET CONFIGURATION
// --------------------------------------------------

const INITIAL_RECONNECT_DELAY = 1_000;
const MAX_RECONNECT_DELAY = 30_000;
const STABLE_CONNECTION_TIME = 10_000;

function getReconnectDelay(attempt) {
  const exponentialDelay = Math.min(
    INITIAL_RECONNECT_DELAY * 2 ** attempt,
    MAX_RECONNECT_DELAY
  );
  const jitter = Math.random() * exponentialDelay * 0.25;
  return exponentialDelay + jitter;
}

// --------------------------------------------------
// MAIN APPLICATION
// --------------------------------------------------

export default function App() {
  const [scooters, setScooters] = useState([]);
  const [events, setEvents] = useState([]);
  const [currentTime, setCurrentTime] = useState(Date.now());

  const [connected, setConnected] = useState(false);
  const [wsError, setWsError] = useState("");
  const [apiLoading, setApiLoading] = useState(true);
  const [apiError, setApiError] = useState("");

  // Re-evaluate per-scooter freshness without requiring another MQTT message.
  useEffect(() => {
    const timer = setInterval(() => setCurrentTime(Date.now()), FRESHNESS_CHECK_INTERVAL_MS);
    return () => clearInterval(timer);
  }, []);

  // Initial REST snapshot and WebSocket lifecycle.
  useEffect(() => {
    let disposed = false;
    let reconnectTimer = null;
    let stableTimer = null;
    let currentSocket = null;
    let reconnectAttempt = 0;
    const controller = new AbortController();

    async function fetchInitialTelemetry() {
      try {
        const response = await fetch(`${API_BASE}/api/scooters`, {
          method: "GET",
          signal: controller.signal,
          headers: { Accept: "application/json" },
        });

        if (!response.ok) {
          throw new Error(`Telemetry API returned HTTP ${response.status}`);
        }

        const payload = await response.json();
        const items = normalizeTelemetryResponse(payload);
        if (disposed) return;

        setScooters((current) => items.reduce(upsertTelemetry, current));
        setApiError("");
      } catch (error) {
        if (error.name === "AbortError" || disposed) return;
        console.error("Failed to fetch initial telemetry:", error);
        setApiError(error.message);
      } finally {
        if (!disposed) setApiLoading(false);
      }
    }

    function handleTelemetryMessage(event) {
      try {
        const item = JSON.parse(event.data);
        if (
          !item ||
          typeof item.scooter_id !== "string" ||
          !item.scooter_id ||
          !item.timestamp
        ) {
          throw new Error("Invalid telemetry message structure.");
        }

        setScooters((current) => upsertTelemetry(current, item));

        if (item.status !== "nominal") {
          setEvents((current) => [
            {
              ...item,
              received_at: new Date().toLocaleTimeString(),
            },
            ...current,
          ].slice(0, 12));
        }
      } catch (error) {
        console.error("Failed to process WebSocket telemetry message:", error);
      }
    }

    function scheduleReconnect() {
      if (disposed || reconnectTimer !== null) return;

      const delay = getReconnectDelay(reconnectAttempt);
      reconnectAttempt += 1;
      setWsError(`Connection lost. Reconnecting in ${Math.ceil(delay / 1000)}s.`);
      console.warn(`WebSocket reconnect scheduled in ${Math.round(delay)}ms`);

      reconnectTimer = setTimeout(() => {
        reconnectTimer = null;
        connectWebSocket();
      }, delay);
    }

    function connectWebSocket() {
      if (disposed) return;

      try {
        const socket = new WebSocket(WS_URL);
        currentSocket = socket;

        socket.onopen = () => {
          if (disposed || currentSocket !== socket) {
            socket.close();
            return;
          }

          setConnected(true);
          setWsError("");
          console.info("WebSocket connected:", WS_URL);

          stableTimer = setTimeout(() => {
            if (
              !disposed &&
              currentSocket === socket &&
              socket.readyState === WebSocket.OPEN
            ) {
              reconnectAttempt = 0;
            }
            stableTimer = null;
          }, STABLE_CONNECTION_TIME);
        };

        socket.onmessage = (event) => {
          if (!disposed) handleTelemetryMessage(event);
        };

        socket.onerror = (error) => {
          console.error("WebSocket connection error:", error);
          setWsError("WebSocket connection error.");
          socket.close();
        };

        socket.onclose = () => {
          if (currentSocket !== socket) return;

          if (stableTimer !== null) {
            clearTimeout(stableTimer);
            stableTimer = null;
          }

          currentSocket = null;
          if (disposed) return;

          setConnected(false);
          console.warn("WebSocket disconnected.");
          scheduleReconnect();
        };
      } catch (error) {
        console.error("Failed to initialize WebSocket:", error);
        setConnected(false);
        setWsError(error.message);
        scheduleReconnect();
      }
    }

    fetchInitialTelemetry();
    connectWebSocket();

    return () => {
      disposed = true;
      controller.abort();

      if (reconnectTimer !== null) clearTimeout(reconnectTimer);
      if (stableTimer !== null) clearTimeout(stableTimer);

      if (currentSocket !== null) {
        currentSocket.onopen = null;
        currentSocket.onmessage = null;
        currentSocket.onerror = null;
        currentSocket.onclose = null;
        currentSocket.close();
        currentSocket = null;
      }
    };
  }, []);

  const stats = useMemo(() => {
    const urgent = scooters.filter((item) => item.status === "urgent").length;
    const warning = scooters.filter((item) => item.status === "warning").length;
    return {
      total: scooters.length,
      urgent,
      warning,
      nominal: scooters.length - urgent - warning,
    };
  }, [scooters]);

  return (
    <main className="shell">
      <header className="topbar">
        <div>
          <p className="eyebrow">Fleet Runtime Command</p>
          <h1>EV Pulse</h1>
        </div>

        <div className={`connection ${connected ? "online" : "offline"}`}>
  {connected
    ? "Fleet Data Connected"
    : wsError
      ? "Reconnecting to Fleet"
      : "Connection Lost"}
</div>
      </header>

      {apiError && (
        <div className="api-error-banner" role="alert">
          <strong>Telemetry API unavailable</strong>
          <span>{apiError}</span>
        </div>
      )}

      {wsError && (
        <div className="ws-status-banner" role="status">
          <Radio size={16} />
          <span>{wsError}</span>
        </div>
      )}

      <section className="metrics">
        <Metric icon={<Activity />} label="Active Scooters" value={stats.total} />
        <Metric icon={<Gauge />} label="Nominal" value={stats.nominal} />
        <Metric icon={<AlertTriangle />} label="Warnings" value={stats.warning} />
        <Metric icon={<Wrench />} label="Urgent" value={stats.urgent} />
      </section>

      <section className="content">
        <div className="fleet-panel">
          <div className="panel-heading">
            <h2>Digital Twin Fleet</h2>
            <div className="threshold-summary">
      <Thermometer size={17} />
              <div>
        <strong>Health Monitoring</strong>
        <small>
          Temp: 50°C / 58°C · Voltage: 47V / 44V
        </small>
      </div>
            </div>
          </div>

          <div className="scooter-grid">
            {scooters.map((scooter) => {
              const isLive = isTelemetryFresh(scooter, currentTime);

              return (
                <article
                  className={`scooter-card ${scooter.status}`}
                  key={scooter.scooter_id}
                >
                  <div className="card-head">
                    <div>
                      <h3>{scooter.scooter_id}</h3>
                      <div className="scooter-status">
  <span
    className={`health-badge health-${scooter.status || "unknown"}`}
  >
    {statusLabel(scooter.status)}
  </span>

  <span
    className={`telemetry-state ${
      isLive ? "telemetry-live" : "telemetry-stale"
    }`}
  >
    {isLive ? "LIVE" : "STALE"}
  </span>
</div>
<small className="last-seen">
  Last updated: {formatTimeAgo(scooter.timestamp, currentTime)}
  {scooter.timestamp &&
    Number.isFinite(new Date(scooter.timestamp).getTime()) && (
      <>
        {" · "}
        {new Date(scooter.timestamp).toLocaleTimeString()}
      </>
    )}
</small>

                    </div>
                    <BatteryCharging size={22} />
                  </div>

                  <div className="readings">
                    <Reading label="Temp" value={`${scooter.battery_temp_c?.toFixed(1)} C`} />
                    <Reading label="Voltage" value={`${scooter.battery_voltage?.toFixed(1)} V`} />
                    <Reading label="Motor" value={`${scooter.motor_rpm?.toFixed(0)} rpm`} />
                    <Reading label="Odometer" value={`${scooter.odometer_km?.toFixed(1)} km`} />
                  </div>

                  <div className="trends">
  <div className="trend-item">
    <div className="trend-header">
      <span>Battery Temperature</span>
      <span>°C</span>
    </div>

    <Sparkline
      values={scooter.temp_history || []}
      color="#b91c1c"
    />
  </div>

  <div className="trend-item">
    <div className="trend-header">
      <span>Battery Voltage</span>
      <span>V</span>
    </div>

    <Sparkline
      values={scooter.voltage_history || []}
      color="#0369a1"
    />
  </div>
</div>
                </article>
              );
            })}

            {!scooters.length && (
              <div className="empty">
                {apiLoading
                  ? "Loading telemetry..."
                  : apiError
                    ? "Unable to load fleet telemetry."
                    : "Waiting for simulator telemetry."}
              </div>
            )}
          </div>
        </div>

        <aside className="alerts">
          <h2>Alert Log</h2>
          {events.map((event) => (
            <div
              className={`alert-row ${event.status}`}
              key={`${event.scooter_id}-${event.timestamp}`}
            >
              <span>{event.received_at}</span>
              <strong>{event.scooter_id}</strong>
              <p>
                {statusLabel(event.status)} maintenance signal at{" "}
                {Number(event.battery_temp_c).toFixed(1)} C.
              </p>
            </div>
          ))}
          {!events.length && (
            <div className="empty compact">No active alerts.</div>
          )}
        </aside>
      </section>
    </main>
  );
}

// --------------------------------------------------
// REUSABLE COMPONENTS
// --------------------------------------------------

function Metric({ icon, label, value }) {
  return (
    <div className="metric">
      {icon}
      <span>{label}</span>
      <strong>{value}</strong>
    </div>
  );
}

function Reading({ label, value }) {
  return (
    <div className="reading">
      <span>{label}</span>
      <strong>{value}</strong>
    </div>
  );
}
