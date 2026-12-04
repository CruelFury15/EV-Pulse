# EV Predictive Maintenance & Telemetry Analytics

![Go](https://img.shields.io/badge/Go-1.22-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.12-3776AB?logo=python&logoColor=white)
![Node](https://img.shields.io/badge/Node.js-18%2B-339933?logo=node.js&logoColor=white)
![License](https://img.shields.io/badge/License-MIT-blue)

Real-time EV scooter telemetry (MQTT → Go → InfluxDB 3 → live React dashboard) plus an XGBoost model that predicts battery Remaining Useful Life (RUL) and raises maintenance alerts.

![EV Pulse dashboard with five simulated scooters](docs/images/dashboard.png)

## Table of Contents

1. [Quick Start](#quick-start)
2. [Architecture](#architecture)
3. [Repository Structure](#repository-structure)
4. [Tech Stack](#tech-stack)
5. [Detailed Setup](#detailed-setup)
6. [Environment Variables](#environment-variables)
7. [Verify It Works](#verify-it-works)
8. [API Reference](#api-reference)
9. [XModel Performance](#xmodel-performance)
10. [Troubleshooting](#troubleshooting)
11. [Contributing](#contributing)
12. [License](#license)

---

## Quick Start

Runs the live telemetry dashboard. Assumes Go 1.22+, Node.js 18+, Python 3.12, a Mosquitto broker on `localhost:1883` and an InfluxDB 3 server on `localhost:8181` are already running (see [Detailed Setup](#detailed-setup)). Run each block in its own terminal from the repository root.

```bash
cp .env.example .env                       # then set INFLUXDB3_TOKEN
cd ev-pulse-telemetry/ingestion && go run .
cd ev-pulse-telemetry/simulator && pip install -r requirements.txt && python main.py
cd ev-pulse-telemetry/dashboard && npm install && npm run dev
```

Open http://localhost:5173. Five scooters (`SC-001` to `SC-005`) should appear within a few seconds. See [Verify It Works](#verify-it-works).

---

## Architecture

```mermaid
flowchart LR
    SIM[Python Simulator] -->|MQTT evpulse/telemetry/+| MQTT[Mosquitto Broker]
    MQTT --> ING[Go Ingestion Service :8080]
    ING -->|line protocol| DB[(InfluxDB 3 :8181)]
    ING -->|WebSocket /ws + REST /api/scooters| DASH[React Dashboard :5173]
    XM[XModel API :5001] --> ART[XModel/production artifacts]
    AI[EV-Pulse AI Service :8000] --> ART
```

1. The simulator publishes one JSON reading per scooter per interval to `evpulse/telemetry/<scooter_id>`.
2. The ingestion service subscribes, classifies each reading as `nominal`, `warning` or `urgent`, writes it to InfluxDB, and broadcasts it over WebSocket.
3. The dashboard loads a snapshot from `/api/scooters`, then streams updates from `/ws`.
4. Two Flask services serve the RUL model independently: the standalone XModel API and the EV-Pulse AI service. Both load the same artifacts from `XModel/production/`. Neither is called by the ingestion service or the dashboard yet.

**Status rules** (ingestion service, using `TEMP_WARNING_C`, default `50`):

| Status | Condition |
| --- | --- |
| `urgent` | battery temp ≥ `TEMP_WARNING_C + 8` °C, or voltage ≤ 44 V |
| `warning` | battery temp ≥ `TEMP_WARNING_C` °C, or voltage ≤ 47 V |
| `nominal` | otherwise |

---

## Repository Structure

```text
EV-Pulse/
├── .env.example                  # config template (copy to .env, which is gitignored)
├── LICENSE
├── docs/images/                  # README screenshots
├── ev-pulse-telemetry/           # Real-time telemetry platform
│   ├── ingestion/                # Go: MQTT → InfluxDB 3 + WebSocket/REST
│   ├── ai-service/               # Flask: RUL scoring with XModel artifacts
│   ├── dashboard/                # React 19 + Vite 6 dashboard
│   └── simulator/                # Python MQTT telemetry generator
└── XModel/                       # RUL ML pipeline
    ├── ev_rul_pipeline.py        # training script → production/
    ├── app.py                    # Flask inference API
    ├── model.ipynb               # exploratory analysis
    └── postman_test_data.json    # sample /predict payload (96+ readings)
```

Not committed (gitignored): `.env`, `XModel/EV_Predictive_Maintenance_Dataset.csv`, and the generated `XModel/production/` folder (`reg_model.pkl`, `cls_model.pkl`, `scaler.pkl`, `metadata.json`).

---

## Tech Stack

| Layer | Technology | Version |
| --- | --- | --- |
| Message broker | Eclipse Mosquitto (MQTT) | 2.x |
| Ingestion service | Go, paho.mqtt.golang, gorilla/websocket | 1.22 / 1.4.3 / 1.5.3 |
| Time-series store | InfluxDB 3 (Core or Enterprise) | 3.x |
| Dashboard | React, Vite, lucide-react | 19.0 / 6.0 / 0.468 |
| AI service and XModel API | Flask, XGBoost | 3.1.0 / 2.1.3 |
| ML pipeline | scikit-learn, pandas, numpy, joblib | 1.9.0 / 2.2.3 / 2.2.0 / 1.4.2 |
| Simulator | paho-mqtt | 2.1.0 |
| Config loading | python-dotenv / godotenv | 1.0.1 / 1.5.1 |

> Keep the XModel and AI service on the same Python dependency versions. Pickled models and scalers break across scikit-learn/XGBoost version changes.

---

## Detailed Setup

### Prerequisites

| Tool | Version | Used by |
| --- | --- | --- |
| Python | 3.12 (3.10+ works) | simulator, AI service, XModel |
| Go | 1.22+ | ingestion service |
| Node.js | 18+ (20 LTS recommended; Vite 6 needs 18, 20 or 22+) | dashboard |
| Mosquitto | 2.x | MQTT broker |
| InfluxDB | 3.x | telemetry storage |

Commands below use macOS/Linux shells. Windows PowerShell equivalents:

| macOS / Linux | Windows PowerShell |
| --- | --- |
| `source .venv/bin/activate` | `.venv\Scripts\Activate.ps1` |
| `cp .env.example .env` | `Copy-Item .env.example .env` |
| `cd path/to/dir` | `cd path\to\dir` |

### 1. Configure

```bash
cp .env.example .env
```

All services read `.env` from the repository root. See [Environment Variables](#environment-variables).

### 2. Start Mosquitto and InfluxDB 3

```bash
mosquitto -p 1883

influxdb3 serve --node-id local --object-store file --data-dir ~/.influxdb3
influxdb3 create token --admin            # copy the token into INFLUXDB3_TOKEN in .env
influxdb3 create database telemetry --token <your-token>
```

### 3. Ingestion service

```bash
cd ev-pulse-telemetry/ingestion
go mod download
go run .
```

Expected log: `http listening on :8080` and `subscribed to evpulse/telemetry/+ via tcp://localhost:1883`.

### 4. Simulator

```bash
cd ev-pulse-telemetry/simulator
python -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
python main.py --scooters 5 --interval 1.0
```

`--scooters` sets the fleet size (default `5`); `--interval` sets seconds between readings (default `1.0`).

### 5. Dashboard

```bash
cd ev-pulse-telemetry/dashboard
npm install
npm run dev
```

Opens on http://localhost:5173. To point it at a different ingestion host, set `VITE_INGESTION_API` (default `http://localhost:8080`).

### 6. XModel: train and serve (optional)

Training needs `EV_Predictive_Maintenance_Dataset.csv` in `XModel/` (not committed).

```bash
cd XModel
python -m venv .venv && source .venv/bin/activate
pip install flask==3.1.0 xgboost==2.1.3 scikit-learn==1.9.0 pandas==2.2.3 numpy==2.2.0 joblib==1.4.2 matplotlib python-dotenv==1.0.1

python ev_rul_pipeline.py      # writes artifacts to XModel/production/
python app.py                  # serves on :5001
```

### 7. EV-Pulse AI service (optional)

Requires the `XModel/production/` artifacts from step 6.

```bash
cd ev-pulse-telemetry/ai-service
python -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
python main.py                 # serves on :8000
```

---

## Environment Variables

Defaults below come from `.env.example`; values in parentheses are the in-code fallbacks used when the variable is unset.

| Variable | Default | Used by | Description |
| --- | --- | --- | --- |
| `MQTT_BROKER` | `tcp://localhost:1883` | ingestion, simulator | MQTT broker URL |
| `MQTT_TOPIC` | `evpulse/telemetry/+` | ingestion | Subscription topic |
| `MQTT_PUBLISH_TOPIC_PREFIX` | `evpulse/telemetry` | simulator | Publish prefix; scooter ID is appended |
| `INFLUXDB3_URL` | `http://localhost:8181` | ingestion | InfluxDB 3 base URL |
| `INFLUXDB3_TOKEN` | placeholder (`evpulse-dev-token`) | ingestion | InfluxDB auth token. Must be set. |
| `INFLUXDB3_DATABASE` | `telemetry` | ingestion | Target database |
| `INGESTION_HTTP_ADDR` | `:8080` | ingestion | HTTP/WebSocket listen address |
| `TEMP_WARNING_C` | `50` | ingestion | Battery °C for `warning`; `urgent` is this + 8 |
| `EVPULSE_AI_PORT` | `8000` | AI service | Listen port (falls back to `XMODEL_API_PORT`) |
| `EVPULSE_AI_DEBUG` | `false` | AI service | Flask debug mode |
| `XMODEL_API_PORT` | `5001` | XModel API | Listen port |
| `XMODEL_DEBUG` | `false` | XModel API | Flask debug mode |
| `VITE_INGESTION_API` | (`http://localhost:8080`) | dashboard | Ingestion base URL; not in `.env.example` |

**Reserved, currently unused:** `AI_SERVICE_URL`, `SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `ALERT_FROM`, `ALERT_TO` and `FLASK_SECRET_KEY` are in `.env.example` but no code reads them yet. The ingestion service does not call the AI service, and no email alerts are sent.

---

## Verify It Works

With Mosquitto, InfluxDB, ingestion, simulator and dashboard running:

1. **Health check:**

   ```bash
   curl http://localhost:8080/health
   # ok
   ```

2. **Snapshot API** returns one entry per scooter (five by default):

   ```bash
   curl http://localhost:8080/api/scooters
   ```

   ```json
   [
     {
       "scooter_id": "SC-003",
       "timestamp": "2026-12-04T16:39:06.648795Z",
       "battery_temp_c": 37.24,
       "battery_voltage": 53.9,
       "motor_rpm": 1594.11,
       "odometer_km": 0.316,
       "status": "nominal"
     }
   ]
   ```

3. **Dashboard** at http://localhost:5173 shows:
   - a green **Live** badge (WebSocket connected)
   - **Active Scooters: 5** with cards `SC-001` to `SC-005`
   - temperature (red) and voltage (blue) sparklines updating every second
   - entries in the **Alert Log** once a scooter's battery passes the temp limit (the simulator heats up over a few minutes)

An empty `[]` from `/api/scooters` usually means InfluxDB writes are failing. See [Troubleshooting](#troubleshooting).

---

## API Reference

### Ingestion service (`:8080`)

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/health` | Returns `ok` |
| `GET` | `/api/scooters` | Latest reading per scooter (JSON array, schema above) |
| `WS` | `/ws` | Sends the current snapshot on connect, then one reading per message |

**MQTT input** (published by the simulator to `evpulse/telemetry/<scooter_id>`). The ingestion service adds `status`:

```json
{
  "scooter_id": "SC-001",
  "timestamp": "2026-12-04T16:38:52.573315+00:00",
  "battery_temp_c": 36.23,
  "battery_voltage": 51.92,
  "motor_rpm": 1070.92,
  "odometer_km": 0.018
}
```

**WebSocket message** (`ws://localhost:8080/ws`):

```json
{
  "scooter_id": "SC-001",
  "timestamp": "2026-12-04T16:39:38.120411Z",
  "battery_temp_c": 53.9,
  "battery_voltage": 51.6,
  "motor_rpm": 1742.0,
  "odometer_km": 1.8,
  "status": "warning"
}
```

### XModel API (`:5001`) and EV-Pulse AI service (`:8000`)

Both expose the same endpoints and request/response format. The AI service's `/health` also returns `model_source` and `model_type`.

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/health` | Model version and thresholds |
| `POST` | `/predict` | RUL from 96+ consecutive 15-minute readings (24 h) |
| `POST` | `/predict/single` | RUL from one reading, with padded history (testing only) |

**`GET /health`**

```json
{
  "status": "ok",
  "model_version": "1.0.0",
  "features_expected": 87,
  "critical_threshold_h": 24.0
}
```

**`POST /predict`.** `readings` must contain at least 96 rows at 15-minute intervals. `XModel/postman_test_data.json` is a ready-made payload:

```bash
curl -X POST http://localhost:5001/predict \
  -H "Content-Type: application/json" \
  -d @XModel/postman_test_data.json
```

Request (truncated to one of the 96+ readings):

```json
{
  "vehicle_id": "V_TEST_001",
  "readings": [
    {
      "Timestamp": "2020-01-03 10:00:00",
      "Motor_Temperature": 63.0374,
      "Battery_Temperature": 39.2709,
      "Motor_Vibration": 0.6854,
      "SoH": 0.3902,
      "Power_Consumption": 147.2975,
      "Load_Weight": 874,
      "Motor_Torque": 198.8293,
      "Brake_Pad_Wear": 0.52
    }
  ]
}
```

Response (values are illustrative; they depend on the trained model):

```json
{
  "vehicle_id": "V_TEST_001",
  "rul_predicted_hours": 5.2,
  "rul_conservative_hours": 3.2,
  "failure_probability": 0.9714,
  "is_critical": true,
  "maintenance_alert": true,
  "alert_message": "ALERT: Predicted RUL 3.2h — schedule maintenance now.",
  "thresholds_used": {
    "critical_rul_h": 24.0,
    "cls_threshold": 0.5994,
    "safety_margin_h": 2.0
  }
}
```

Error example (fewer than 96 readings, HTTP 400):

```json
{ "error": "Need at least 96 readings (24h of 15-min data). Got 10." }
```

**`POST /predict/single`.** Send one flat reading. The service builds 24 h of synthetic history around it, so results are approximate:

```bash
curl -X POST http://localhost:5001/predict/single \
  -H "Content-Type: application/json" \
  -d '{
    "vehicle_id": "V_TEST_001",
    "Timestamp": "2020-01-03 10:00:00",
    "Motor_Temperature": 63.0,
    "Battery_Temperature": 39.3,
    "Motor_Vibration": 0.69,
    "SoH": 0.39,
    "Power_Consumption": 147.3,
    "Load_Weight": 874,
    "Motor_Torque": 198.8,
    "Brake_Pad_Wear": 0.52
  }'
```

The response has the same fields as `/predict`, plus:

```json
{ "note": "Single-reading mode — history padded with anchor values. Use /predict for accurate results." }
```

---

## XModel Performance

Hold-out results from `ev_rul_pipeline.py`. The pipeline uses group-aware splits so a vehicle's lifecycle never spans train and test. A regressor predicts RUL, and a classifier flags readings within 24 h of failure.

| Metric | Value |
| --- | --- |
| RMSE | 0.79 h |
| MAE | 0.58 h |
| R² | 0.9980 |
| ROC-AUC | 0.9997 |
| Hybrid Precision | 98.57% |
| Hybrid Recall | 99.08% |
| Hybrid F1 | 0.9882 |

---

## Troubleshooting

| Symptom | Cause / fix |
| --- | --- |
| Dashboard shows nothing and `/api/scooters` returns `[]` | Readings are only broadcast after a successful InfluxDB write. Check the ingestion log for `influx write failed`, then verify `INFLUXDB3_URL`, `INFLUXDB3_TOKEN` and that the `telemetry` database exists. |
| `mqtt connect failed` | Mosquitto is not running or `MQTT_BROKER` is wrong. |
| Dashboard badge stays offline | Ingestion is not reachable at `VITE_INGESTION_API` (default `http://localhost:8080`). |
| AI service / XModel fails on startup with `FileNotFoundError` | `XModel/production/` is missing. Run `python ev_rul_pipeline.py` first. |
| Unpickling errors or odd predictions | Python dependency versions differ from the ones used for training. Reinstall the pinned versions. |

---

## Contributing

Issues and pull requests are welcome.

1. Fork the repo and create a branch: `git checkout -b feature/my-change`.
2. Keep changes focused, and update this README if behavior or configuration changes.
3. Before opening a PR, check that `go build ./...` passes in `ev-pulse-telemetry/ingestion` and `npm run build` passes in `ev-pulse-telemetry/dashboard`.
4. Never commit `.env`, datasets or model artifacts.

This project is set up for local development and demos. Docker Compose, CI and automated tests are good next steps and welcome contributions.

---

## License

Released under the [MIT License](LICENSE).
