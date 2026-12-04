# EV-Pulse

**Real-Time Electric Vehicle Telemetry and Predictive Maintenance Platform**

EV-Pulse is a telemetry monitoring platform designed to collect, process, store, and visualize electric vehicle sensor data in real time. It uses MQTT for telemetry communication, a Go-based ingestion service for processing incoming messages, InfluxDB for time-series storage, and WebSockets for live dashboard updates.

The platform also includes **XModel**, a Python-based experimental machine learning component developed for Remaining Useful Life (RUL) estimation and predictive-maintenance research.

## Overview

The repository contains the following components:

- A Python telemetry simulator that publishes scooter readings to Mosquitto over MQTT.
- A Go ingestion service that consumes MQTT messages, writes telemetry to InfluxDB, maintains an in-memory latest-state snapshot, and broadcasts updates over WebSockets.
- A React dashboard that loads the latest snapshot over HTTP and receives subsequent readings over a WebSocket.
- A Flask AI wrapper and a separate XModel Flask API for RUL inference using locally available exported XGBoost artifacts.
- An XModel training pipeline and experiment scripts for experimental RUL research.

The live telemetry and dashboard path is implemented. The Go ingestion service is configured to send inference requests to the standalone XModel API at `http://127.0.0.1:5001/predict`. The React dashboard does not currently display XModel predictions.

## Key Features

### Implemented

- MQTT telemetry simulation and ingestion.
- In-memory latest-vehicle state plus REST snapshot retrieval.
- InfluxDB time-series writes and startup restoration of the latest stored state.
- WebSocket delivery of live telemetry with reconnect handling in the dashboard.
- Dashboard telemetry history sparklines and temperature/voltage warnings.
- Configurable HTTP CORS for the ingestion API.
- Go ingestion tests for telemetry parsing, status classification, and HTTP/WebSocket behavior.
- XModel training pipeline, export workflow, and Flask inference endpoints.

### Experimental

- XGBoost RUL regression and critical-failure classification.
- `/predict/single` padded-history validation endpoint.
- Maintenance alert text generated from predicted RUL and failure probability.

The ML features are research functionality. Their existence does not establish validated real-world EV failure prediction.

## System Architecture

![EV-Pulse architecture diagram](assets/Ev-Pulse-Architecture.png)

The solid arrows show the implemented telemetry and dashboard paths. The Go-to-XModel HTTP request path is active in the local configuration; the React dashboard is not currently connected to XModel predictions.

## Technology Stack

| Component | Technology |
| --- | --- |
| Telemetry simulator | Python 3, Paho MQTT, python-dotenv |
| MQTT broker | Eclipse Mosquitto |
| Ingestion | Go, Paho MQTT, Gorilla WebSocket |
| Time-series database | InfluxDB 3-compatible HTTP API |
| Dashboard | React 19, Vite 6, Lucide React |
| ML and inference | Python, Flask, XGBoost, pandas, scikit-learn, NumPy, joblib |

## Data Flow

1. The simulator creates five scooter states by default and publishes one reading per configured interval.
2. The MQTT broker forwards messages on topics such as `evpulse/telemetry/<scooter_id>`.
3. The Go service validates and normalizes each reading, calculates a nominal, warning, or critical status, and makes updates available to connected clients.
4. The service writes telemetry to InfluxDB and maintains its latest-state map.
5. The dashboard retrieves `/api/scooters` for an initial snapshot and connects to `/ws` for live updates.
6. Independently, XModel can train from its research dataset and export model artifacts. Its Flask APIs can consume a 96-reading history at 15-minute intervals and return experimental RUL estimates.

## Project Structure

```text
EV-Pulse/
|-- .env.example
|-- .gitignore
|-- .vscode/
|   |-- settings.json
|   `-- tasks.json
|-- assets/
|   `-- Ev-Pulse-Architecture.png
|-- ev-pulse-telementry/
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
|-- XModel/
|   |-- app.py
|   |-- ev_rul_pipeline.py
|   |-- model.ipynb
|   |-- postman_test_data.json
|   |-- data/
|   |   `-- raw/
|   |       `-- EV_Predictive_Maintenance_Dataset_15min.csv
|   |-- production/                # Generated local model artifacts
|   `-- experiments/
|       |-- run_ablation.py
|       |-- run_ablation_convergence.py
|       |-- run_ablation_extended.py
|       `-- results/               # Generated experiment outputs
`-- README.md
```

**Local-only or generated paths:** `.env`, virtual environments, dashboard dependencies/build output, InfluxDB runtime data, and simulator state are excluded from Git. CSV datasets, `XModel/production/` model artifacts, and generated experiment results are also excluded or ignored as large/generated files. Supply or generate the ML artifacts before running the corresponding workflows.

## Prerequisites

- Python 3.12 recommended for the repository virtual environments.
- Go 1.22 or newer.
- Node.js and npm compatible with Vite 6.
- A running Mosquitto MQTT broker on the configured host and port.
- A running InfluxDB 3 server or compatible HTTP endpoint.
- PowerShell for the Windows-oriented setup examples and VS Code tasks.

Docker, Kubernetes, CI/CD, and cloud deployment are not currently included or verified as application deployment methods.

## Environment Configuration

Copy the template and update the values for your local environment:

```powershell
Copy-Item .env.example .env
```

Important variables:

| Variable | Purpose | Default/example |
| --- | --- | --- |
| `MQTT_BROKER` | MQTT broker URL | `tcp://localhost:1883` |
| `MQTT_TOPIC` | Ingestion subscription topic | `evpulse/telemetry/+` |
| `MQTT_PUBLISH_TOPIC_PREFIX` | Simulator publish topic prefix | `evpulse/telemetry` |
| `INFLUXDB3_URL` | InfluxDB HTTP API URL | `http://localhost:8181` |
| `INFLUXDB3_TOKEN` | InfluxDB authentication token | Set a local token for your server |
| `INFLUXDB3_DATABASE` | InfluxDB database name | `telemetry` |
| `INGESTION_HTTP_ADDR` | Go HTTP listen address | `:8080` |
| `INGESTION_CORS_ORIGIN` | Allowed HTTP dashboard origin | `http://localhost:5173` |
| `TEMP_WARNING_C` | Temperature warning threshold | Set according to the application configuration |
| `AI_SERVICE_URL` | URL used by the AI service integration | Set for your local setup |
| `EVPULSE_AI_PORT` | EV-Pulse Flask AI wrapper port | `8000` |
| `EVPULSE_AI_DEBUG` | AI wrapper debug setting | Keep disabled outside local development |
| `XMODEL_API_PORT` | Standalone XModel Flask port | `5001` |
| `XMODEL_DEBUG` | XModel debug setting | Keep disabled outside local development |
| `FLASK_SECRET_KEY` | Flask application secret | Use a unique, locally generated secret |
| `VITE_INGESTION_API` | Dashboard ingestion API base URL | Defaults to `http://localhost:8080` |

SMTP settings (`SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `ALERT_FROM`, and `ALERT_TO`) are available for the optional alert-email configuration. Leave them unset when email notifications are not being used.

The `.env` file contains local configuration and credentials and is ignored by Git. Do not commit real tokens, passwords, email credentials, or Flask secrets. `.env.example` should contain placeholders and non-sensitive defaults only.

## Local Setup

### 1. Create the Python environment

From the repository root:

```powershell
python -m venv .venv
.\.venv\Scripts\Activate.ps1
python -m pip install -r ev-pulse-telementry\ai-service\requirements.txt
python -m pip install -r ev-pulse-telementry\simulator\requirements.txt
```

### 2. Install Go dependencies

```powershell
Push-Location ev-pulse-telementry\ingestion
go mod download
Pop-Location
```

### 3. Install dashboard dependencies

Use `npm ci` to install the exact dependency versions recorded in the lockfile:

```powershell
Push-Location ev-pulse-telementry\dashboard
npm ci
Pop-Location
```

### 4. Start external dependencies

Start the Mosquitto broker using the installation or Windows service configured on your machine. The broker must be reachable at the `MQTT_BROKER` address in `.env` (normally `tcp://localhost:1883`).

For this local Windows setup, start InfluxDB 3 in a separate PowerShell terminal:

```powershell
& "C:\influxdb3\influxdb3.exe" serve `
    --node-id evpulse-local `
    --object-store file `
    --data-dir "C:\Directory\Repository\EV-Pulse\ev-pulse-telementry\data\influxdb3"
```

Keep this terminal open. Run InfluxDB normally; do not add the admin-token recovery flag during routine startup. The `.env` file must contain the valid `INFLUXDB3_TOKEN` and the matching database name.

### 5. Prepare XModel separately (optional)

The research dataset and exported model artifacts are not committed to this repository:

- Place the required research CSV at the path expected by `XModel/ev_rul_pipeline.py` before running training.
- Run the XModel training workflow to generate the required artifacts under `XModel/production/`.
- Install the Python dependencies required by XModel before starting either ML Flask service.

The repository does not distribute the research dataset or trained model artifacts. The telemetry simulator, Go ingestion service, and dashboard can be run without the ML artifacts.

## Running the Application (Windows PowerShell)

The commands below use the current local repository path:

`C:\Directory\Repository\EV-Pulse`

Open a **separate PowerShell terminal for each long-running service**. Start Mosquitto and InfluxDB first. Keep each service terminal open.

**Terminal 1 - Go ingestion service**

```powershell
Set-Location "C:\Directory\Repository\EV-Pulse\ev-pulse-telementry\ingestion"
go run .
```

**Terminal 2 - Telemetry simulator**

Use the repository virtual environment from the repository root:

```powershell
Set-Location "C:\Directory\Repository\EV-Pulse"
.\.venv\Scripts\python.exe .\ev-pulse-telementry\simulator\main.py --scooters 5 --interval 1.0
```

**Terminal 3 - Standalone XModel Flask API**

This is the API called by Go ingestion. Its configured endpoint is `http://127.0.0.1:5001/predict`.

```powershell
Set-Location "C:\Directory\Repository\EV-Pulse"
.\.venv\Scripts\python.exe .\XModel\app.py
```

Expected local API address: `http://127.0.0.1:5001`

**Terminal 4 - React dashboard**

```powershell
Set-Location "C:\Directory\Repository\EV-Pulse\ev-pulse-telementry\dashboard"
npm run dev
```

Open `http://localhost:5173` in your browser.

### Optional: EV-Pulse AI wrapper

The separate AI wrapper runs on port `8000`. It is not required for the Go-to-XModel integration described above. Start it only when you specifically need to test that separate service:

```powershell
Set-Location "C:\Directory\Repository\EV-Pulse"
.\.venv\Scripts\python.exe .\ev-pulse-telementry\ai-service\main.py
```

Do not start both Flask services merely to enable Go inference. Go uses `XMODEL_PREDICT_URL`, which is configured locally as `http://127.0.0.1:5001/predict`.

## Testing

Run the Go ingestion unit tests:

```powershell
Push-Location ev-pulse-telementry\ingestion
go test ./...
Pop-Location
```

Run the Go race detector to check for data races in concurrent code:

```powershell
Push-Location ev-pulse-telementry\ingestion
go test -race ./...
Pop-Location
```

Build the React dashboard:

```powershell
Push-Location ev-pulse-telementry\dashboard
npm run build
Pop-Location
```

The ML component can be checked using its health and prediction endpoints. Its `/health` routes indicate whether artifacts loaded successfully; `POST /predict/single` can be used for a single-history validation request when the required artifacts are available.

There is not currently a full automated end-to-end test suite spanning MQTT, InfluxDB, WebSockets, the dashboard, and ML services.

## XModel - ML Component

XModel is an experimental RUL estimation pipeline. It:

- Reads the research dataset expected by `ev_rul_pipeline.py`.
- Sorts data by vehicle lifecycle and creates past-only rolling, rate-of-change, stress, and interaction features.
- Uses group-aware splitting to avoid mixing lifecycle samples between train and test sets.
- Exports an XGBoost regressor, XGBoost classifier, scaler, and metadata under `XModel/production/`.
- Exposes `GET /health`, `POST /predict`, and `POST /predict/single` through Flask.

### ML Research Status

XModel currently contains an experimental RUL prediction pipeline. Its existing results were obtained using a modified synthetic dataset and should not be interpreted as validated real-world EV failure predictions. Dataset lineage, target validity, and generalization to independently observed vehicle lifecycles remain unresolved and require further validation.

Strong internal experimental metrics do not establish real-world predictive performance. Model outputs should therefore be treated as research estimates, not operational maintenance decisions.

## Known Limitations

- The React dashboard is not connected to XModel or the EV-Pulse AI service.
- The Go ingestion service sends HTTP inference requests to the configured XModel `/predict` endpoint. This does not by itself establish that the model inputs are semantically aligned with the research training data or that the returned RUL estimates are validated.
- The dashboard does not currently display XModel predictions. The compatibility and scientific validity of the live telemetry-to-XModel feature pipeline still require separate verification.
- `/predict/single` pads a synthetic 24-hour history and is a validation convenience, not a production RUL measurement.
- MQTT and HTTP communication are intended for local development unless separately secured.
- InfluxDB restoration depends on query support and credentials in the configured server.
- No production secret manager, authentication system, role-based access control (RBAC), or multi-tenant isolation is implemented.
- WebSocket origin policy requires explicit production hardening; HTTP CORS configuration alone does not secure WebSocket connections.
- No automated Docker, Kubernetes, CI/CD, or managed cloud deployment path has been completed.

## Security

- Keep `.env` out of source control and rotate any credential that may have been exposed.
- Use a dedicated InfluxDB token with only the permissions required by the application.
- Restrict MQTT broker access with authentication and transport security for non-local deployments.
- Put network authentication and TLS in front of the ingestion and Flask APIs before exposing them beyond a trusted network.
- Configure `INGESTION_CORS_ORIGIN` narrowly for HTTP requests.
- Validate WebSocket origins explicitly before exposing the WebSocket endpoint outside a trusted development environment.
- Keep Flask debug mode disabled in deployed environments.
- Replace or harden the development MQTT, database, and API setup before production use.

## Future Improvements

- Complete WebSocket ping/pong heartbeat handling and read deadlines.
- Add explicit WebSocket origin allowlisting.
- Verify slow-client behavior using actual network connections.
- Implement graceful server shutdown.
- Connect XModel to real, time-aligned EV lifecycle records and independently verified failure labels.
- Feed cleaned historical dashboard readings into the ML feature pipeline.
- Integrate RUL predictions into the ingestion service and dashboard after validating the data pipeline.
- Add API authentication and MQTT/InfluxDB transport security.
- Add end-to-end and ML model tests.
- Add model versioning, drift monitoring, calibration, and reproducible experiment reporting.
- Add containerized local orchestration only after it is implemented and tested.
- Add CI/CD and cloud deployment only after local integration is stable and validated.
