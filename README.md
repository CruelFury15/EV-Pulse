# EV Predictive Maintenance & Telemetry Analytics

A multi-component project covering real-time EV telemetry ingestion
and battery Remaining Useful Life (RUL) estimation.
The repository is organised into two primary workstreams, each with its own
service, model, and API.

---

## Table of Contents

1. [Architecture & Tech Stack](#architecture--tech-stack)
2. [Project Structure](#project-structure)
3. [Workstreams](#workstreams)
   - [EV-Pulse — Real-Time Telemetry Platform](#ev-pulse--real-time-telemetry-platform)
   - [XModel — RUL Prediction Pipeline](#xmodel--rul-prediction-pipeline)
4. [Key Engineering Decisions](#key-engineering-decisions)
5. [Setup & Configuration](#setup--configuration)
6. [API Reference](#api-reference)

---

## Architecture & Tech Stack

```
┌─────────────────────────────────────────────────────────────────┐
│                        EV-Pulse Platform                        │
│                                                                 │
│  [Simulator] ──MQTT──► [Ingestion / Go] ──► [InfluxDB 3]        │
│                               │                    │            │
│                          WebSocket            SQL API           │
│                               │                    │            │
│                         [Dashboard / React] ◄───────┘           │
│                               │                                 │
│                         [AI Service / Flask] ◄── XModel         │
└─────────────────────────────────────────────────────────────────┘

┌───────────────────────────────┐
│       XModel RUL API          │
│   Flask · XGBoost · 87 features │
│  Hybrid classifier + regressor │
└───────────────────────────────┘
```

| Layer | Technology | Version |
|---|---|---|
| Telemetry broker | Mosquitto MQTT | — |
| Ingestion service | Go | 1.22 |
| Time-series store | InfluxDB 3 | — |
| Real-time transport | WebSocket (gorilla) | 1.5.3 |
| Dashboard | React + Vite | 19.0.0 / 6.0.7 |
| Dashboard icons | Lucide React | 0.468.0 |
| AI service (EV-Pulse) | Flask + XGBoost | 3.1.0 / 2.1.3 |
| RUL API (XModel) | Flask + XGBoost | — |
| ML pipeline (AI service) | scikit-learn, pandas, numpy | 1.9.0 / 2.2.3 / 2.2.0 |
| ML pipeline (XModel) | scikit-learn, pandas, numpy | 1.9.0 / 2.3.3 |
| Simulator MQTT client | Paho MQTT | 2.1.0 |
| Secret management | python-dotenv / godotenv | 1.0.1 / 1.5.1 |

---

## Project Structure

```
EV-Pulse/
├── .env                          # secrets — gitignored
├── .env.example                  # template — safe to commit
├── .gitignore
│
├── EV-Pulse/                     # Real-time telemetry platform
│   ├── ingestion/                # Go service: MQTT → InfluxDB + WebSocket
│   │   ├── main.go
│   │   ├── go.mod
│   │   └── go.sum
│   ├── ai-service/               # Flask: XModel RUL scoring
│   │   ├── main.py
│   │   └── requirements.txt
│   ├── dashboard/                # React + Vite live dashboard
│   │   ├── src/
│   │   │   ├── App.jsx
│   │   │   ├── main.jsx
│   │   │   ├── styles.css
│   │   │   └── components/
│   │   │       └── Sparkline.jsx
│   │   ├── package.json
│   │   └── vite.config.js
│   ├── simulator/                # Telemetry data generator
│   │   ├── main.py
│   │   └── requirements.txt
│   ├── mosquitto/                # MQTT broker config
│   │   └── config/
│   └── data/                     # Data storage directory
│
└── XModel/                       # Production RUL ML pipeline
    ├── ev_rul_pipeline.py        # Full training pipeline (run once)
    ├── app.py                    # Flask inference API
    ├── model.ipynb               # Exploratory analysis notebook
    ├── postman_test_data.json    # 100-reading test payload
    ├── EV_Predictive_Maintenance_Dataset.csv
    └── production/               # saved artefacts — gitignored
       ├── reg_model.pkl
       ├── cls_model.pkl
       ├── scaler.pkl
       └── metadata.json
```

---

## Workstreams

### EV-Pulse — Real-Time Telemetry Platform

A streaming pipeline that ingests scooter telemetry over MQTT, persists it to
InfluxDB 3, and broadcasts live updates to a React dashboard over WebSocket.

**Data flow:**

```
Simulator ──► MQTT broker ──► Go ingestion service
                                    ├── InfluxDB 3 (line protocol write)
                                    ├── WebSocket hub (live broadcast)
                                    └── /api/scooters (REST snapshot)
                                             │
                                        React Dashboard
                                             │
                                      Flask AI service
                                      (XModel RUL + alert)
```

**AI service:** Loads the XModel production XGBoost regressor, classifier, scaler,
and metadata from `XModel/production` for RUL and maintenance-alert scoring.

---

### XModel — RUL Prediction Pipeline

End-to-end ML pipeline for predicting battery Remaining Useful Life in hours,
with a companion binary classifier that raises maintenance alerts when RUL ≤ 24h.

**Dataset:** 585 vehicles × ~300 readings each (15-min intervals), RUL
decreasing monotonically from ~75h to 0 within each lifecycle.

**Model performance (held-out vehicles):**

| Metric | Value |
|---|---|
| RMSE | 0.79 h |
| MAE | 0.58 h |
| R² | 0.9980 |
| ROC-AUC | 0.9997 |
| Hybrid Precision | 98.57% |
| Hybrid Recall | 99.08% |
| Hybrid F1 | 0.9882 |

Cross-validation RMSE: `0.82 ± 0.02 h` across 5 GroupKFold folds.

**Engineered features (87 total):** raw sensors, 1h/6h/24h rolling mean/std/max
per sensor (past-only via `.shift(1)`), rate-of-change at 1h and 6h lag, three
stress indicators (thresholded), two interaction terms, elapsed service hours.

---

## Key Engineering Decisions

### 1. Vehicle-aware train/test split (GroupShuffleSplit + GroupKFold)

A random row-level split would place early lifecycle readings of a vehicle in
training and late lifecycle readings in test. The model would then be evaluated
on data it has effectively already seen (same vehicle, same degradation curve).
`GroupShuffleSplit` by `Vehicle_ID` ensures every vehicle's complete lifecycle
is assigned to exactly one partition. The same constraint is applied during
cross-validation with `GroupKFold`.

### 2. Past-only rolling features via `.shift(1)`

Rolling window statistics (mean, std, max) are computed then shifted one step
forward before being used as features. Without the shift, the current reading's
own value contributes to its own rolling feature — a form of look-ahead that
inflates training metrics but does not exist at inference time.

### 3. `elapsed_hours` instead of normalised lifecycle position

An earlier iteration used `lifecycle_pct = 1 - (RUL / max_RUL)` as a feature.
This is algebraically equivalent to the target and constitutes direct data
leakage — the model can reconstruct RUL from it without learning any sensor
pattern. Replacing it with `elapsed_hours` (seconds since first observation)/
3600) preserves temporal context using information available in production
(vehicle service entry timestamp) without encoding the target.

### 4. Hybrid alert system (classifier OR regression)

A pure regression threshold (`RUL ≤ 24h → alert`) misses cases where the model
underestimates RUL. A pure classifier threshold misses cases where the regressor
correctly predicts a low RUL but the classifier probability falls below the
threshold. The hybrid system fires an alert when **either** condition is true,
and applies a 2-hour safety margin to regression predictions in critical zones.
This minimises missed failures at the cost of a small increase in false alarms
(1 in 58 alerts is a false alarm; 1 in 109 actual failures is missed).

### 5. Go for the ingestion service

The ingestion service is I/O-bound (MQTT subscribe → HTTP write to InfluxDB →
WebSocket broadcast). Go's goroutine scheduler handles this concurrency model
efficiently without the GIL constraint of Python. The service maintains a
thread-safe in-memory snapshot (`sync.RWMutex`) so the REST `/api/scooters`
endpoint can serve the latest state of all scooters without a database query.

### 6. XGBoost over deep learning for tabular RUL data

Tree-based models outperform neural networks on tabular data with structured
degradation signals when the dataset is under ~200k rows. XGBoost's
`early_stopping_rounds=30` provides built-in regularisation against overfitting
without requiring a separate validation set configuration. L1 (`reg_alpha=0.1`)
and L2 (`reg_lambda=1.0`) penalties are applied in addition to the structural
regularisation from `max_depth=5` and `min_child_weight=5`.

### 7. Threshold optimisation on precision-recall curve

The optimal classification threshold is determined by maximising F1 on the
precision-recall curve of the validation set rather than using the default 0.5.
For a safety-critical alert system, recall is weighted more heavily than
precision — a missed failure has higher operational cost than a false alarm. The
selected threshold (`0.5994`) achieves 99.08% recall.

---

## Setup & Configuration

### Prerequisites

- Python 3.12 (for XModel)
- Go 1.22+
- Node.js 18+
- Mosquitto MQTT broker
- InfluxDB 3

### Environment variables

Copy `.env.example` to `.env` and fill in values:

```bash
cp .env.example .env
```

Key variables:

| Variable | Description |
|---|---|
| `INFLUXDB3_TOKEN` | InfluxDB authentication token |
| `INFLUXDB3_URL` | InfluxDB base URL |
| `MQTT_BROKER` | MQTT broker address |
| `XMODEL_API_PORT` | Port for XModel Flask API (default: 5001) |
| `XMODEL_DEBUG` | Enable Flask debug mode (default: false) |

### XModel RUL Pipeline & API

```bash
cd XModel
python -m venv .venv
.venv\Scripts\Activate.ps1
pip install flask xgboost scikit-learn==1.9.0 pandas==2.3.3 numpy joblib matplotlib python-dotenv

# Train the model (writes artefacts to production/)
python ev_rul_pipeline.py

# Start the API
python app.py
```

### EV-Pulse ingestion service

```bash
cd EV-Pulse/ingestion
go mod download
go run main.go
```

### EV-Pulse AI service

```bash
cd EV-Pulse/ai-service
pip install -r requirements.txt
python main.py
```

### EV-Pulse Simulator

```bash
cd EV-Pulse/simulator
pip install -r requirements.txt
python main.py --scooters 5 --interval 1.0
```

### Dashboard

```bash
cd EV-Pulse/dashboard
npm install
npm run dev
```

---

## API Reference

### XModel — `GET /health`

```json
{ "status": "ok", "model_version": "1.0.0", "features_expected": 87, "critical_threshold_h": 24.0 }
```

---

### XModel — `POST /predict`

Accepts a sliding window of the last 96+ sensor readings for one vehicle and
returns an RUL estimate with a maintenance alert.

**Body:**
```json
{
  "vehicle_id": "V_0001",
  "readings": [
    {
      "Timestamp":           "2020-01-03 10:00:00",
      "Motor_Temperature":   68.5,
      "Battery_Temperature": 42.1,
      "Motor_Vibration":     1.12,
      "SoH":                 0.76,
      "Power_Consumption":   151.3,
      "Load_Weight":         850,
      "Motor_Torque":        198.4,
      "Brake_Pad_Wear":      0.61
    }
    // ... minimum 96 readings at 15-min intervals
  ]
}
```

**Response:**
```json
{
  "vehicle_id":             "V_0001",
  "rul_predicted_hours":    5.20,
  "rul_conservative_hours": 3.20,
  "failure_probability":    0.9714,
  "is_critical":            true,
  "maintenance_alert":      true,
  "alert_message":          "ALERT: Predicted RUL 3.2h — schedule maintenance now.",
  "thresholds_used": {
    "critical_rul_h":   24.0,
    "cls_threshold":    0.5994,
    "safety_margin_h":  2.0
  }
}
```

---

### XModel — `POST /predict/single`

Accepts one sensor reading and pads history internally for quick testing.
Not suitable for production use — rolling window features are computed on
synthetic constant history.

**Body:** single reading object (same keys as one element of `readings` above).

---

### EV-Pulse AI Service — `GET /health`

Health check endpoint for the AI service.

**Response:**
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

---

### EV-Pulse AI Service — `POST /predict`

Predicts RUL and maintenance alerts using the XModel production artefacts.
Accepts the same payload format as XModel `/predict` endpoint.

**Body:** Same as XModel `/predict` endpoint (vehicle_id + readings array).

**Response:** Same as XModel `/predict` endpoint.

---

### EV-Pulse AI Service — `POST /predict/single`

Quick-test endpoint that accepts a single reading and pads history internally.
Same payload and response format as XModel `/predict/single`.

---

### EV-Pulse Ingestion Service — `GET /health`

Health check endpoint for the Go ingestion service.

**Response:** `ok`

---

### EV-Pulse Ingestion Service — `GET /api/scooters`

Returns a snapshot of the latest telemetry for all scooters from the in-memory hub.

**Response:**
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

---

### EV-Pulse Ingestion Service — `WebSocket /ws`

WebSocket endpoint for real-time telemetry updates. Each message contains a single
telemetry reading with the same schema as `/api/scooters` response items.
#   E V - P u l s e  
 