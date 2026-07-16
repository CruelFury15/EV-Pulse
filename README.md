# EV Internship — Predictive Maintenance & Charging Analytics

A multi-component internship project covering real-time EV telemetry ingestion,
charging load prediction, and battery Remaining Useful Life (RUL) estimation.
The repository is organised into three independent workstreams, each with its own
service, model, and API.

---

## Table of Contents

1. [Architecture & Tech Stack](#architecture--tech-stack)
2. [Project Structure](#project-structure)
3. [Workstreams](#workstreams)
   - [Week-1 — Charging Load Prediction](#week-1--charging-load-prediction)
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
│                         [AI Service / FastAPI] ◄── heuristic    │
└─────────────────────────────────────────────────────────────────┘

┌──────────────────────────┐    ┌───────────────────────────────┐
│  Week-1 Charging API     │    │  XModel RUL API               │
│  Flask · scikit-learn    │    │  Flask · XGBoost · 87 features │
│  Linear Reg + PyTorch NN │    │  Hybrid classifier + regressor │
└──────────────────────────┘    └───────────────────────────────┘
```

| Layer | Technology | Version |
|---|---|---|
| Telemetry broker | Mosquitto MQTT | — |
| Ingestion service | Go | 1.22 |
| Time-series store | InfluxDB 3 | — |
| Real-time transport | WebSocket (gorilla) | 1.5.3 |
| Dashboard | React 19 + Vite 6 | — |
| AI service (EV-Pulse) | FastAPI + Uvicorn | 0.115.6 / 0.34.0 |
| Charging API (Week-1) | Flask + scikit-learn + PyTorch | 1.9.0 / 2.13.0 |
| RUL API (XModel) | Flask + XGBoost | 2.x |
| ML pipeline | scikit-learn, pandas, numpy | 1.9.0 / 2.3.3 |
| Secret management | python-dotenv / godotenv | — |

---

## Project Structure

```
EV-Internship/
├── .env                          # secrets — gitignored
├── .env.example                  # template — safe to commit
├── .gitignore
│
├── Week-1/                       # Charging load prediction
│   ├── notebook.ipynb            # EDA, model training, evaluation
│   ├── app.py                    # Flask API (LR + PyTorch endpoints)
│   ├── models/                   # saved artefacts — gitignored
│   │   ├── lr_model.pkl
│   │   ├── scaler.pkl
│   │   ├── imputer.pkl
│   │   ├── model.pth
│   │   └── feature_columns.json
│   └── postman_test_data.json
│
├── EV-Pulse/                     # Real-time telemetry platform
│   ├── ingestion/                # Go service: MQTT → InfluxDB + WebSocket
│   │   └── main.go
│   ├── ai-service/               # FastAPI: heuristic / ML RUL scoring
│   │   ├── main.py
│   │   ├── schemas.py
│   │   └── requirements.txt
│   ├── dashboard/                # React + Vite live dashboard
│   │   └── src/
│   ├── simulator/                # Telemetry data generator
│   └── mosquitto/                # MQTT broker config
│
└── XModel/                       # Production RUL ML pipeline
    ├── ev_rul_pipeline.py        # Full training pipeline (run once)
    ├── app.py                    # Flask inference API
    ├── model.ipynb               # Exploratory analysis notebook
    ├── postman_test_data.json    # 100-reading test payload
    └── production/               # saved artefacts — gitignored
        ├── reg_model.pkl
        ├── cls_model.pkl
        ├── scaler.pkl
        └── metadata.json
```

---

## Workstreams

### Week-1 — Charging Load Prediction

Predicts the energy consumed (kWh) for an EV charging session using two models
trained on apartment building charging records merged with local traffic data.

**Models**

| Model | Architecture | R² |
|---|---|---|
| Linear Regression | scikit-learn baseline | — |
| Neural Network | PyTorch: 42→56→26→1, ReLU | — |

**Input features (42):** plug-in hour, plug-out hour, duration, traffic density
(2 sensors), one-hot encoded user type, month, weekday, time-of-day category,
duration category.

**Data preprocessing decisions:**
- European decimal comma (`,`) replaced before numeric casting — the dataset
  uses `,` as decimal separator which `pd.to_numeric` does not handle natively.
- Categorical encoding via `pd.get_dummies` rather than `OrdinalEncoder` because
  there is no ordinal relationship between weekday/month values.
- `SimpleImputer(strategy='mean')` applied after encoding to handle the 34 rows
  where `End_plugout` is missing.

---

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
                                      FastAPI AI service
                                      (RUL % + status)
```

**AI service:** Falls back to a physics-informed heuristic when no trained model
file is present, so the service remains functional without a training run.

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

- Python 3.12 (for Week-1 and XModel — PyTorch does not support 3.14 yet)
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
| `WEEK1_API_PORT` | Port for Week-1 Flask API (default: 5000) |
| `XMODEL_API_PORT` | Port for XModel Flask API (default: 5001) |
| `XMODEL_DEBUG` | Enable Flask debug mode (default: false) |

### Week-1 API

```bash
cd Week-1
python -m venv .venv
.venv\Scripts\Activate.ps1
pip install flask torch==2.13.0 scikit-learn==1.9.0 pandas==2.3.3 joblib python-dotenv
python app.py
```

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
uvicorn main:app --reload --port 8000
```

### Dashboard

```bash
cd EV-Pulse/dashboard
npm install
npm run dev
```

---

## API Reference

### Week-1 — `POST /predict/lr`

Predicts charging load (kWh) using the Linear Regression model.

**Body:** flat JSON with 42 pre-processed, StandardScaler-scaled feature keys
(see `postman_test_data.json` for a complete example).

**Response:**
```json
{ "prediction": 12.34 }
```

---

### Week-1 — `POST /predict/pytorch`

Predicts charging load (kWh) using the PyTorch neural network.

**Body:**
```json
{ "input": [/* 42 floats in feature_columns.json order */] }
```

---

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
