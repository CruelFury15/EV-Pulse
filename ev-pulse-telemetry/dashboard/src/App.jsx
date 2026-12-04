import React from "react";
import { Activity, AlertTriangle, BatteryCharging, Gauge, Radio, Thermometer, Wrench } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import Sparkline from "./components/Sparkline.jsx";

const API_BASE = import.meta.env.VITE_INGESTION_API || "http://localhost:8080";
const WS_BASE = API_BASE.replace("http", "ws");
const STATUS_ORDER = { urgent: 0, warning: 1, nominal: 2 };

function upsertTelemetry(items, item) {
  const next = new Map(items.map((current) => [current.scooter_id, current]));
  const previous = next.get(item.scooter_id);
  const temp_history = [...(previous?.temp_history || []), item.battery_temp_c].slice(-18);
  const voltage_history = [...(previous?.voltage_history || []), item.battery_voltage].slice(-18);
  next.set(item.scooter_id, { ...previous, ...item, temp_history, voltage_history });
  return [...next.values()].sort((a, b) => STATUS_ORDER[a.status] - STATUS_ORDER[b.status] || a.scooter_id.localeCompare(b.scooter_id));
}

function statusLabel(status) {
  if (status === "urgent") return "Urgent";
  if (status === "warning") return "Warning";
  return "Nominal";
}

export default function App() {
  const [scooters, setScooters] = useState([]);
  const [events, setEvents] = useState([]);
  const [connected, setConnected] = useState(false);
  const [tempLimit, setTempLimit] = useState(50);

  useEffect(() => {
    fetch(`${API_BASE}/api/scooters`)
      .then((response) => response.json())
      .then((items) => setScooters(items.reduce(upsertTelemetry, [])))
      .catch(() => {});

    const ws = new WebSocket(`${WS_BASE}/ws`);
    ws.onopen = () => setConnected(true);
    ws.onclose = () => setConnected(false);
    ws.onmessage = (event) => {
      const item = JSON.parse(event.data);
      setScooters((current) => upsertTelemetry(current, item));
      if (item.status !== "nominal") {
        setEvents((current) => [{ ...item, received_at: new Date().toLocaleTimeString() }, ...current].slice(0, 12));
      }
    };
    return () => ws.close();
  }, []);

  const stats = useMemo(() => {
    const urgent = scooters.filter((item) => item.status === "urgent").length;
    const warning = scooters.filter((item) => item.status === "warning").length;
    return { total: scooters.length, urgent, warning, nominal: scooters.length - urgent - warning };
  }, [scooters]);

  return (
    <main className="shell">
      <header className="topbar">
        <div>
          <p className="eyebrow">Fleet Runtime Command</p>
          <h1>EV Pulse</h1>
        </div>
        <div className={`connection ${connected ? "online" : "offline"}`}>
          <Radio size={18} />
          {connected ? "Live" : "Offline"}
        </div>
      </header>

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
            <div className="threshold">
              <Thermometer size={17} />
              <label htmlFor="tempLimit">Temp limit</label>
              <input id="tempLimit" type="number" value={tempLimit} onChange={(event) => setTempLimit(event.target.value)} />
            </div>
          </div>
          <div className="scooter-grid">
            {scooters.map((scooter) => (
              <article className={`scooter-card ${scooter.status}`} key={scooter.scooter_id}>
                <div className="card-head">
                  <div>
                    <h3>{scooter.scooter_id}</h3>
                    <span>{statusLabel(scooter.status)}</span>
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
                  <Sparkline values={scooter.temp_history || []} color="#b91c1c" />
                  <Sparkline values={scooter.voltage_history || []} color="#0369a1" />
                </div>
              </article>
            ))}
            {!scooters.length && <div className="empty">Waiting for simulator telemetry.</div>}
          </div>
        </div>

        <aside className="alerts">
          <h2>Alert Log</h2>
          {events.map((event) => (
            <div className={`alert-row ${event.status}`} key={`${event.scooter_id}-${event.timestamp}`}>
              <span>{event.received_at}</span>
              <strong>{event.scooter_id}</strong>
              <p>{statusLabel(event.status)} maintenance signal at {event.battery_temp_c.toFixed(1)} C.</p>
            </div>
          ))}
          {!events.length && <div className="empty compact">No active alerts.</div>}
        </aside>
      </section>
    </main>
  );
}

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
