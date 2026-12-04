# EV-Pulse

**Real-time electric vehicle telemetry and predictive maintenance platform**

![Go](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python-3.12-3776AB?logo=python&logoColor=white)
![Node](https://img.shields.io/badge/Node.js-18%2B-339933?logo=node.js&logoColor=white)
![License](https://img.shields.io/badge/License-MIT-blue)

EV-Pulse collects, processes, stores, and visualizes electric vehicle sensor data in real time. MQTT carries the telemetry, a Go ingestion service processes it, InfluxDB stores it as time series, and WebSockets push live updates to a React dashboard.

The repository also includes **XModel**, an experimental Python machine learning component for Remaining Useful Life (RUL) estimation and predictive-maintenance research.

![EV-Pulse dashboard with five simulated scooters](docs/images/dashboard.png)

## Table of Contents

1. [Quick Start](#quick-start)
2. [Key Features](#key-features)
3. [System Architecture](#system-architecture)
4. [Technology Stack](#technology-stack)
5. [Project Structure](#project-structure)
6. [Prerequisites](#prerequisites)
7. [Environment Configuration](#environment-configuration)
8. [Local Setup](#local-setup)
9. [Running the Application](#running-the-application)
10. [Verify It Works](#verify-it-works)
11. [Testing](#testing)
12. [API Reference](#api-reference)
13. [XModel - ML Component](#xmodel---ml-component)
14. [Known Limitations](#known-limitations)
15. [Security](#security)
16. [Future Improvements](#future-improvements)
17. [Contributing](#contributing)
18. [License](#license)

---

## Quick Start

Assumes Mosquitto (`localhost:1883`) and InfluxDB 3 (`localhost:8181`) are already running. Run each long-running command in its own terminal from the repository root.

```bash
cp .env.example .env                 # set INFLUXDB3_TOKEN
cd ev-pulse-telemetry/ingestion && go run .
python ev-pulse-telemetry/simulator/main.py --scooters 5 --interval 1.0
cd ev-pulse-telemetry/dashboard && npm ci && npm run dev
```

Open http://localhost:5173. Five scooters (`SC-001` to `SC-005`) should appear within a few seconds. Full instructions are in [Local Setup](#local-setup).

---

## Key Features

### Implemented

- MQTT telemetry simulation and ingestion.
- In-memory latest-vehicle state plus REST snapshot retrieval.
- InfluxDB time-series writes, and restoration of the latest stored state at startup.
- WebSocket delivery of live telemetry, with reconnect handling in the dashboard.
- Dashboard telemetry history sparklines and temperature/voltage warnings.
- Configurable HTTP CORS for the ingestion API.
- Go ingestion tests for telemetry parsing, status classification, and HTTP/WebSocket behavior.
- XModel training pipeline, export workflow, and Flask inference endpoints.

### Experimental

- XGBoost RUL regression and critical-failure classification.
- `/predict/single` validation endpoint, which pads a single reading into a synthetic history.
- Maintenance alert text generated from predicted RUL and failure probability.

The ML features are research functionality. Their existence does not establish validated real-world EV failure prediction.

---

## System Architecture

```mermaid
flowchart LR
    SIM[Python Simulator] -->|MQTT evpulse/telemetry/+| MQTT[Mosquitto Broker]
    MQTT --> ING[Go Ingestion Service :8080]
    ING -->|write / restore| DB[(InfluxDB 3 :8181)]
    ING -->|REST /api/scooters + WebSocket /ws| DASH[React Dashboard :5173]
    ING -->|HTTP POST /predict| XM[XModel Flask API :5001]
    XM --> ART[XModel/production artifacts]
    AI[EV-Pulse AI Wrapper :8000] -.->|optional, standalone| ART
```

Solid arrows are implemented paths. The Go-to-XModel HTTP request path is active in the local configuration. The React dashboard is not connected to XModel predictions yet.

### Components

| Component | Role |
| --- | --- |
| Telemetry simulator | Publishes scooter readings to Mosquitto over MQTT |
| Go ingestion service | Consumes MQTT, writes to InfluxDB, keeps a latest-state snapshot, broadcasts over WebSocket, calls XModel `/predict` |
| React dashboard | Loads the snapshot over HTTP, then streams readings over WebSocket |
| XModel Flask API | RUL inference from locally exported XGBoost artifacts (port `5001`) |
| EV-Pulse AI wrapper | Separate Flask service over the same artifacts (port `8000`), optional |
| XModel pipeline and experiments | Training, export, and ablation experiments for RUL research |

### Data Flow

1. The simulator creates five scooter states by default and publishes one reading per configured interval.
2. The MQTT broker forwards messages on topics such as `evpulse/telemetry/<scooter_id>`.
3. The Go service validates and normalizes each reading and classifies it as `nominal`, `warning`, or `urgent` (see [status rules](#status-rules)).
4. The service writes telemetry to InfluxDB, updates its latest-state map, and broadcasts the update to connected clients.
5. The dashboard fetches `/api/scooters` for an initial snapshot and connects to `/ws` for live updates.
6. Separately, XModel trains on its research dataset and exports model artifacts. Its Flask APIs accept a 96-reading history at 15-minute intervals and return experimental RUL estimates.

#### Status rules

| Status | Condition (`TEMP_WARNING_C` defaults to `50`) |
| --- | --- |
| `urgent` | battery temp ≥ `TEMP_WARNING_C + 8` °C, or voltage ≤ 44 V |
| `warning` | battery temp ≥ `TEMP_WARNING_C` °C, or voltage ≤ 47 V |
| `nominal` | otherwise |

---

## Technology Stack

| Component | Technology |
| --- | --- |
| Telemetry simulator | Python 3, Paho MQTT 2.1, python-dotenv |
| MQTT broker | Eclipse Mosquitto 2.x |
| Ingestion | Go 1.22+, Paho MQTT, Gorilla WebSocket |
| Time-series database | InfluxDB 3 (Core or Enterprise) |
| Dashboard | React 19, Vite 6, Lucide React |
| ML and inference | Python, Flask 3.1, XGBoost 2.1, pandas, scikit-learn 1.9, NumPy, joblib |

Keep XModel and the AI wrapper on the same Python dependency versions. Pickled models and scalers break when scikit-learn or XGBoost versions change.

---

## Project Structure

```text
EV-Pulse/
|-- .env.example
|-- .gitignore
|-- LICENSE
|-- README.md
|-- .vscode/
|   |-- settings.json
|   `-- tasks.json                 # "EV Pulse: Start ..." tasks for each service
|-- assets/
|   `-- Ev-Pulse-Architecture.png
|-- docs/
|   `-- images/
|       `-- dashboard.png          # README screenshot
|-- ev-pulse-telemetry/
|   |-- ai-service/
|   |   |-- main.py
|   |   `-- requirements.txt
|   |-- dashboard/
|   |   |-- src/
|   |   |   |-- App.jsx
|   |   |   |-- main.jsx
|   |   |   |-- styles.css
|   |   |   `-- components/
|   |   |       `-- Sparkline.jsx
|   |   |-- index.html
|   |   |-- package.json
|   |   `-- vite.config.js
|   |-- data/
|   |   `-- influxdb3/             # Local InfluxDB runtime data
|   |-- ingestion/
|   |   |-- main.go
|   |   |-- main_test.go
|   |   |-- go.mod
|   |   `-- go.sum
|   |-- mosquitto/
|   |   `-- config/                # Broker configuration
|   `-- simulator/
|       |-- main.py
|       `-- requirements.txt
`-- XModel/
    |-- app.py
    |-- ev_rul_pipeline.py
    |-- model.ipynb
    |-- postman_test_data.json
    |-- data/
    |   `-- raw/
    |       `-- EV_Predictive_Maintenance_Dataset_15min.csv
    |-- production/                # Generated local model artifacts
    `-- experiments/
        |-- run_ablation.py
        |-- run_ablation_convergence.py
        |-- run_ablation_extended.py
        `-- results/               # Generated experiment outputs
```

**Not in Git (local or generated):**
- `.env` and virtual environments
- dashboard `node_modules/` and build output
- InfluxDB runtime data and simulator state
- CSV datasets
- `XModel/production/` model artifacts
- experiment results

Supply or generate the ML artifacts before running the ML workflows.

---

## Prerequisites

| Tool | Version | Used by |
| --- | --- | --- |
| Python | 3.12 recommended | simulator, AI wrapper, XModel |
| Go | 1.22+ | ingestion service |
| Node.js + npm | Node 18+ (20 LTS recommended; Vite 6 supports 18, 20, 22+) | dashboard |
| Mosquitto | 2.x, reachable at `MQTT_BROKER` | MQTT broker |
| InfluxDB | 3.x, reachable at `INFLUXDB3_URL` | telemetry storage |

The setup works on Windows, macOS, and Linux. Commands are shown for both PowerShell and bash/zsh. The VS Code tasks in `.vscode/tasks.json` target Windows PowerShell.

Docker, Kubernetes, CI/CD, and cloud deployment are not included or verified as deployment methods yet.

---

## Environment Configuration

Copy the template, then edit the values for your machine:

```powershell
# Windows PowerShell
Copy-Item .env.example .env
```

```bash
# macOS / Linux
cp .env.example .env
```

| Variable | Purpose | Default |
| --- | --- | --- |
| `MQTT_BROKER` | MQTT broker URL | `tcp://localhost:1883` |
| `MQTT_TOPIC` | Ingestion subscription topic | `evpulse/telemetry/+` |
| `MQTT_PUBLISH_TOPIC_PREFIX` | Simulator publish topic prefix | `evpulse/telemetry` |
| `INFLUXDB3_URL` | InfluxDB HTTP API URL | `http://localhost:8181` |
| `INFLUXDB3_TOKEN` | InfluxDB authentication token | none. Create one with `influxdb3 create token --admin` |
| `INFLUXDB3_DATABASE` | InfluxDB database name | `telemetry` |
| `INGESTION_HTTP_ADDR` | Go HTTP listen address | `:8080` |
| `INGESTION_ALLOWED_ORIGINS` | Comma-separated allowed dashboard origins (required in production; `*` rejected) | `http://localhost:5173,http://127.0.0.1:5173` |
| `TEMP_WARNING_C` | Battery temperature (°C) for `warning`; `urgent` is this + 8 | `50` |
| `XMODEL_PREDICT_URL` | XModel endpoint called by Go ingestion | `http://127.0.0.1:5001/predict` |
| `AI_SERVICE_URL` | AI wrapper URL. Ingestion does not use it (it calls `XMODEL_PREDICT_URL`) | `http://localhost:8000` |
| `EVPULSE_AI_PORT` | AI wrapper port | `8000` |
| `EVPULSE_AI_DEBUG` | AI wrapper Flask debug mode | `false` |
| `XMODEL_API_PORT` | Standalone XModel Flask port | `5001` |
| `XMODEL_DEBUG` | XModel Flask debug mode | `false` |
| `FLASK_SECRET_KEY` | Flask application secret | placeholder. Generate one with `python -c "import secrets; print(secrets.token_hex(32))"` |
| `VITE_INGESTION_API` | Dashboard ingestion API base URL (not in `.env.example`) | `http://localhost:8080` |

The optional alert-email settings are `SMTP_HOST`, `SMTP_PORT` (`587`), `SMTP_USERNAME`, `SMTP_PASSWORD`, `ALERT_FROM` and `ALERT_TO`. Leave them unset if you don't use email notifications.

`.env` holds local configuration and credentials and is gitignored. Do not commit real tokens, passwords, email credentials, or Flask secrets. `.env.example` should only contain placeholders and non-sensitive defaults.

---

## Local Setup

Run all commands from the repository root.

### 1. Create the Python environment

```powershell
# Windows PowerShell
python -m venv .venv
.\.venv\Scripts\Activate.ps1
python -m pip install -r ev-pulse-telemetry\ai-service\requirements.txt
python -m pip install -r ev-pulse-telemetry\simulator\requirements.txt
```

```bash
# macOS / Linux
python3 -m venv .venv
source .venv/bin/activate
python -m pip install -r ev-pulse-telemetry/ai-service/requirements.txt
python -m pip install -r ev-pulse-telemetry/simulator/requirements.txt
```

### 2. Install Go dependencies

```bash
cd ev-pulse-telemetry/ingestion
go mod download
cd ../..
```

### 3. Install dashboard dependencies

`npm ci` installs the exact versions recorded in the lockfile:

```bash
cd ev-pulse-telemetry/dashboard
npm ci
cd ../..
```

### 4. Start external dependencies

**Mosquitto.** Start the broker as a service or in its own terminal. It must be reachable at `MQTT_BROKER` (normally `tcp://localhost:1883`):

```bash
mosquitto -p 1883
```

**InfluxDB 3.** Start it in a separate terminal and keep that terminal open:

```powershell
# Windows PowerShell (adjust the influxdb3.exe path to your install)
& "C:\influxdb3\influxdb3.exe" serve `
    --node-id evpulse-local `
    --object-store file `
    --data-dir ".\ev-pulse-telemetry\data\influxdb3"
```

```bash
# macOS / Linux
influxdb3 serve --node-id evpulse-local --object-store file \
    --data-dir ./ev-pulse-telemetry/data/influxdb3
```

On first run, create a token and the database, then put the token in `.env` as `INFLUXDB3_TOKEN`:

```bash
influxdb3 create token --admin
influxdb3 create database telemetry --token <your-token>
```

For routine startups, run InfluxDB without the admin-token recovery flag.

### 5. Prepare XModel (optional)

The research dataset and exported model artifacts are not committed.

1. Put the research CSV at the path `XModel/ev_rul_pipeline.py` expects (see `DATA_PATH` in that file).
2. Install the XModel dependencies:

   ```bash
   pip install flask==3.1.0 xgboost==2.1.3 scikit-learn==1.9.0 pandas==2.2.3 numpy==2.2.0 joblib==1.4.2 matplotlib python-dotenv==1.0.1
   ```

3. Train and export the artifacts to `XModel/production/`:

   ```bash
   python XModel/ev_rul_pipeline.py
   ```

The simulator, Go ingestion service, and dashboard all run without the ML artifacts.

---

## Running the Application

Start Mosquitto and InfluxDB first. Then open a separate terminal for each service below, starting each from the repository root, and keep them all open. In VS Code you can instead run the **EV Pulse: Start all** task.

**Terminal 1: Go ingestion service**

```bash
cd ev-pulse-telemetry/ingestion
go run .
```

**Terminal 2: Telemetry simulator** (with the virtual environment activated)

```bash
python ev-pulse-telemetry/simulator/main.py --scooters 5 --interval 1.0
```

`--scooters` sets the fleet size (default `5`). `--interval` sets the seconds between readings (default `1.0`).

**Terminal 3: Standalone XModel Flask API** (optional, needs the XModel artifacts)

Go ingestion calls this API at `XMODEL_PREDICT_URL` (`http://127.0.0.1:5001/predict`).

```bash
python XModel/app.py
```

**Terminal 4: React dashboard**

```bash
cd ev-pulse-telemetry/dashboard
npm run dev
```

Open http://localhost:5173.

**Optional: EV-Pulse AI wrapper**

This separate service runs on port `8000`. Go inference does not need it, so don't start both Flask services just to enable inference. Start it only when you want to test this service on its own:

```bash
python ev-pulse-telemetry/ai-service/main.py
```

On Windows, use backslashes in the paths, or run `.\.venv\Scripts\python.exe` directly without activating the venv.

---

## Verify It Works

With Mosquitto, InfluxDB, ingestion, the simulator, and the dashboard running:

1. Check that ingestion is healthy:

   ```bash
   curl http://localhost:8080/health
   # ok
   ```

2. Check that the snapshot API returns one entry per scooter (five by default):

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

3. The dashboard at http://localhost:5173 should show:
   - a green **Live** badge
   - **Active Scooters: 5**, with cards `SC-001` to `SC-005`
   - temperature (red) and voltage (blue) sparklines that update every second
   - entries in the **Alert Log** once a battery crosses the temperature limit (the simulated batteries heat up over a few minutes)

If `/api/scooters` returns `[]`, check the ingestion log for InfluxDB write errors and verify `INFLUXDB3_URL`, `INFLUXDB3_TOKEN`, and the database name.

---

## Testing

```bash
cd ev-pulse-telemetry/ingestion
go test ./...          # unit tests
go test -race ./...    # race detector for concurrent code
cd ../dashboard
npm run build          # production build of the dashboard
```

To check the ML component, call its `/health` route, which shows whether the artifacts loaded. When the artifacts are available, you can send `POST /predict/single` as a quick validation request.

There is no automated end-to-end test suite spanning MQTT, InfluxDB, WebSockets, the dashboard, and the ML services yet.

---

## API Reference

### Ingestion service (`:8080`)

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/health` | Returns `ok` |
| `GET` | `/api/scooters` | Latest reading per scooter (JSON array, schema shown in [Verify It Works](#verify-it-works)) |
| `WS` | `/ws` | Sends the current snapshot on connect, then one reading per message |

**MQTT input** (`evpulse/telemetry/<scooter_id>`). Ingestion adds `status` to each reading:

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

### XModel API (`:5001`) and AI wrapper (`:8000`)

Both services use the same request and response formats. The AI wrapper's `/health` also returns `model_source` and `model_type`.

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/health` | Model version, feature count, thresholds |
| `POST` | `/predict` | RUL from 96+ consecutive 15-minute readings (24 h) |
| `POST` | `/predict/single` | RUL from one reading with padded synthetic history (validation only) |

**`GET /health`**

```json
{
  "status": "ok",
  "model_version": "1.0.0",
  "features_expected": 87,
  "critical_threshold_h": 24.0
}
```

**`POST /predict`.** `XModel/postman_test_data.json` is a ready-made payload with 96+ readings:

```bash
curl -X POST http://localhost:5001/predict \
  -H "Content-Type: application/json" \
  -d @XModel/postman_test_data.json
```

Request (only one of the 96+ readings shown):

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

Response (values are illustrative and depend on the trained model):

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

If you send fewer than 96 readings, you get HTTP 400:

```json
{ "error": "Need at least 96 readings (24h of 15-min data). Got 10." }
```

**`POST /predict/single`.** Send one flat reading. The response has the same fields as `/predict`, plus a `note` saying the history was padded.

```bash
curl -X POST http://localhost:5001/predict/single \
  -H "Content-Type: application/json" \
  -d '{"vehicle_id": "V_TEST_001", "Timestamp": "2020-01-03 10:00:00",
       "Motor_Temperature": 63.0, "Battery_Temperature": 39.3, "Motor_Vibration": 0.69,
       "SoH": 0.39, "Power_Consumption": 147.3, "Load_Weight": 874,
       "Motor_Torque": 198.8, "Brake_Pad_Wear": 0.52}'
```

---

## XModel - ML Component

XModel is an experimental RUL estimation pipeline. It:

- Reads the research dataset expected by `ev_rul_pipeline.py`.
- Sorts data by vehicle lifecycle. It creates rolling, rate-of-change, stress, and interaction features that use only past readings.
- Uses group-aware splitting so lifecycle samples never mix between train and test sets.
- Exports an XGBoost regressor, an XGBoost classifier, a scaler, and metadata to `XModel/production/`.
- Exposes `GET /health`, `POST /predict`, and `POST /predict/single` through Flask.

`XModel/experiments/` contains feature-ablation scripts (`run_ablation.py`, `run_ablation_convergence.py`, `run_ablation_extended.py`). They compare elapsed-time-only, telemetry-only, and combined feature sets on identical vehicle-level splits. They write results to `XModel/experiments/results/` and never modify `XModel/production/`.

### ML Research Status

The existing results come from a modified synthetic dataset. They should not be read as validated real-world EV failure predictions. Dataset lineage, target validity, and generalization to independently observed vehicle lifecycles are unresolved and need further validation.

Strong internal metrics do not establish real-world predictive performance. Treat model outputs as research estimates, not as operational maintenance decisions.

---

## Known Limitations

- The React dashboard is not connected to XModel or the AI wrapper and does not display predictions.
- Go ingestion sends HTTP inference requests to XModel `/predict`. That alone does not show that live telemetry inputs match the research training data semantically, or that the returned RUL estimates are valid. The telemetry-to-XModel feature pipeline needs separate verification.
- `/predict/single` pads a synthetic 24-hour history. It is a validation convenience, not a production RUL measurement.
- MQTT and HTTP communication are meant for local development unless separately secured.
- Restoring state from InfluxDB depends on query support and credentials on the configured server.
- There is no production secret manager, authentication, role-based access control (RBAC), or multi-tenant isolation.
- The WebSocket origin policy needs explicit production hardening, because HTTP CORS configuration alone does not secure WebSocket connections.
- There is no automated Docker, Kubernetes, CI/CD, or managed cloud deployment path yet.

---

## Security

- Keep `.env` out of source control, and rotate any credential that may have been exposed.
- Use a dedicated InfluxDB token with only the permissions the application needs.
- For non-local deployments, protect the MQTT broker with authentication and transport security.
- Put network authentication and TLS in front of the ingestion and Flask APIs before exposing them beyond a trusted network.
- Set `INGESTION_ALLOWED_ORIGINS` narrowly for HTTP requests.
- Validate WebSocket origins explicitly before exposing `/ws` outside a trusted development environment.
- Keep Flask debug mode disabled in deployed environments.
- Replace or harden the development MQTT, database, and API setup before production use.

---

## Future Improvements

- WebSocket ping/pong heartbeats and read deadlines.
- An explicit WebSocket origin allowlist.
- Slow-client behavior verified over real network connections.
- Graceful server shutdown.
- XModel connected to real, time-aligned EV lifecycle records with independently verified failure labels.
- Cleaned historical dashboard readings fed into the ML feature pipeline.
- RUL predictions shown in the ingestion service and dashboard, once the data pipeline is validated.
- API authentication and MQTT/InfluxDB transport security.
- End-to-end and ML model tests.
- Model versioning, drift monitoring, calibration, and reproducible experiment reports.
- Containerized local orchestration, added only once it is implemented and tested.
- CI/CD and cloud deployment, added only once local integration is stable and validated.

---

## Contributing

Issues and pull requests are welcome.

1. Fork the repository and create a branch: `git checkout -b feature/my-change`.
2. Keep changes focused. Update this README if behavior or configuration changes.
3. Before opening a PR, run `go test ./...` in `ev-pulse-telemetry/ingestion` and `npm run build` in `ev-pulse-telemetry/dashboard`.
4. Never commit `.env`, datasets, or model artifacts.

---

## License

Released under the [MIT License](LICENSE).
