# EV Predictive Maintenance & Telemetry Analytics

A real-time EV telemetry and predictive maintenance project that combines MQTT-driven scooter data ingestion, a React dashboard, and an XGBoost-based RUL prediction pipeline.

## Overview

This repository contains two core workstreams:

- EV-Pulse: live telemetry collection, ingestion, storage, and dashboarding.
- XModel: battery remaining useful life (RUL) prediction and maintenance alerting.

The system is designed to detect degradation patterns from EV telemetry and surface them through a web dashboard and prediction APIs.

## Table of Contents

1. [Architecture](#architecture)
2. [Repository Structure](#repository-structure)
3. [Workstreams](#workstreams)
4. [Tech Stack](#tech-stack)
5. [Setup & Configuration](#setup--configuration)
6. [API Reference](#api-reference)
7. [Notes](#notes)

---

## Architecture

```mermaid
flowchart LR
    SIM[Simulator] --> MQTT[MQTT Broker]
    MQTT --> ING[Go Ingestion Service]
    ING --> DB[(InfluxDB 3)]
    ING --> WS[WebSocket Hub]
    WS --> DASH[React Dashboard]
    DASH --> AI[Flask AI Service]
    AI --> XMODEL[XModel Production Artifacts]
```

### System Flow

- The simulator publishes telemetry over MQTT.
- The Go ingestion service receives messages and writes them to InfluxDB.
- The same service broadcasts the latest state over WebSocket to the dashboard.
- The Flask AI service loads the XModel production artifacts and exposes prediction endpoints.

---

## Repository Structure

```text
EV-Pulse/
├── .env                          # secrets — gitignored
├── .env.example                  # template — safe to commit
├── .gitignore
├── EV-Pulse/                     # Real-time telemetry platform
│   ├── ingestion/                # Go service: MQTT → InfluxDB + WebSocket
│   │   ├── main.go
│   │   ├── go.mod
│   │   └── go.sum
│   ├── ai-service/               # Flask service for XModel scoring
│   │   ├── main.py
│   │   └── requirements.txt
│   ├── dashboard/                # React + Vite dashboard
│   │   ├── src/
│   │   ├── package.json
│   │   └── vite.config.js
│   ├── simulator/                # Telemetry generator
│   │   ├── main.py
│   │   └── requirements.txt
│   ├── mosquitto/                # MQTT broker config
│   │   └── config/
│   └── data/                     # Runtime data directory
├── XModel/                       # Production RUL ML pipeline
│   ├── app.py                    # Flask inference API
│   ├── ev_rul_pipeline.py        # Training pipeline
│   ├── model.ipynb               # exploratory analysis
│   ├── postman_test_data.json    # sample payloads
│   ├── EV_Predictive_Maintenance_Dataset.csv
│   └── production/               # saved model artefacts
│       ├── reg_model.pkl
│       ├── cls_model.pkl
│       ├── scaler.pkl
│       └── metadata.json
└── README.md
```

---

## Workstreams

### EV-Pulse — Real-Time Telemetry Platform

This workstream ingests scooter telemetry over MQTT, stores it in InfluxDB 3, and exposes the latest state via a WebSocket and REST snapshot endpoint.

**Key responsibilities:**

- MQTT ingest from simulator or external devices
- real-time telemetry processing in Go
- time-series persistence in InfluxDB
- live dashboard updates with React
- AI-powered scoring integration through the Flask service

### XModel — RUL Prediction Pipeline

This workstream trains and serves the production RUL model used for battery health and maintenance forecasting.

**Pipeline summary:**

- sensor preprocessing and feature creation
- group-aware splitting to avoid leakage across vehicle lifecycles
- hybrid regression + classification alert logic
- model export into `XModel/production`
- API access through `XModel/app.py`

**Performance summary:**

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

## Tech Stack

| Layer | Technology | Version |
| --- | --- | --- |
| Telemetry broker | Mosquitto MQTT | — |
| Ingestion service | Go | 1.22 |
| Time-series store | InfluxDB 3 | — |
| Real-time transport | WebSocket (gorilla) | 1.5.3 |
| Dashboard | React + Vite | 19.0.0 / 6.0.7 |
| Dashboard icons | Lucide React | 0.468.0 |
| AI service | Flask + XGBoost | 3.1.0 / 2.1.3 |
| RUL API | Flask + XGBoost | — |
| ML pipeline | scikit-learn, pandas, numpy | 1.9.0 / 2.2.3 / 2.2.0 |
| Simulator client | Paho MQTT | 2.1.0 |
| Secret management | python-dotenv / godotenv | 1.0.1 / 1.5.1 |

> Compatibility note: the Python ML services should be kept on the same dependency versions. Pickled models, scalers, and metadata are sensitive to dependency drift.

---

## Setup & Configuration

### Prerequisites

- Python 3.12
- Go 1.22+
- Node.js 18+
- Mosquitto MQTT broker
- InfluxDB 3

### Environment Variables

Copy `.env.example` to `.env` and populate the required values:

```bash
cp .env.example .env
```

| Variable | Description |
| --- | --- |
| `INFLUXDB3_TOKEN` | InfluxDB authentication token |
| `INFLUXDB3_URL` | InfluxDB base URL |
| `MQTT_BROKER` | MQTT broker address |
| `XMODEL_API_PORT` | XModel API port (default `5001`) |
| `XMODEL_DEBUG` | Flask debug flag |

### 1) XModel training and API

```bash
cd XModel
python -m venv .venv
.venv\Scripts\Activate.ps1
pip install flask xgboost scikit-learn==1.9.0 pandas==2.2.3 numpy==2.2.0 joblib matplotlib python-dotenv

# Train the model and write artefacts to production/
python ev_rul_pipeline.py

# Start the API
python app.py
```

### 2) EV-Pulse ingestion service

```bash
cd EV-Pulse/ingestion
go mod download
go run main.go
```

### 3) EV-Pulse AI service

```bash
cd EV-Pulse/ai-service
pip install -r requirements.txt
python main.py
```

### 4) EV-Pulse simulator

```bash
cd EV-Pulse/simulator
pip install -r requirements.txt
python main.py --scooters 5 --interval 1.0
```

### 5) Dashboard

```bash
cd EV-Pulse/dashboard
npm install
npm run dev
```

---

## API Reference

### XModel — `GET /health`

```json
{
  "status": "ok",
  "model_version": "1.0.0",
  "features_expected": 87,
  "critical_threshold_h": 24.0
}
```

### XModel — `POST /predict`

Accepts a sliding window of the last 96+ sensor readings for one vehicle and returns an RUL estimate with a maintenance alert.

**Request body:**

```json
{
  "vehicle_id": "V_0001",
  "readings": [
    {
      "Timestamp": "2020-01-03 10:00:00",
      "Motor_Temperature": 68.5,
      "Battery_Temperature": 42.1,
      "Motor_Vibration": 1.12,
      "SoH": 0.76,
      "Power_Consumption": 151.3,
      "Load_Weight": 850,
      "Motor_Torque": 198.4,
      "Brake_Pad_Wear": 0.61
    }
  ]
}
```

**Response:**

```json
{
  "vehicle_id": "V_0001",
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

### XModel — `POST /predict/single`

Accepts one sensor reading and pads missing history internally for quick validation. This is not intended for production use.

### EV-Pulse AI Service — `GET /health`

```json
{
  "status": "ok",
  "model_source": "/path/to/XModel/production",
  "model_version": "1.0.0",
  "model_type": "XGBoost regressor + XGBoost classifier",
  "features_expected": 87,
  "critical_threshold_h": 24.0
}
```

### EV-Pulse AI Service — `POST /predict`

Predicts RUL and maintenance alerts using the XModel production artefacts. Same request/response format as the XModel `/predict` endpoint.

### EV-Pulse AI Service — `POST /predict/single`

Quick validation endpoint using a single payload and internally padded history.

### EV-Pulse Ingestion Service — `GET /health`

```text
ok
```

### EV-Pulse Ingestion Service — `GET /api/scooters`

Returns a snapshot of the latest telemetry state for all scooters.

```json
[
  {
    "scooter_id": "SC-001",
    "timestamp": "2024-01-01T00:00:00Z",
    "battery_temp_c": 45.2,
    "battery_voltage": 52.1,
    "motor_rpm": 850.0,
    "odometer_km": 123.456,
    "status": "nominal"
  }
]
```

### EV-Pulse Ingestion Service — WebSocket `/ws`

Emits a single telemetry reading per message with the same schema as the `/api/scooters` response item.

---

## Notes

- The project expects a consistent Python dependency baseline across the XModel and AI service workloads.
- The repository is intended for local development and demonstration rather than managed production deployment.
- For enterprise or production deployment, adding orchestration (Docker Compose or Kubernetes), CI, and automated tests would be the next step.
