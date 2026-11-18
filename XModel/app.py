"""
EV Predictive Maintenance — Flask API
======================================
POST /predict        — raw sensor readings → RUL prediction + alert
POST /predict/single — single reading quick test
GET  /health         — liveness check
"""

import os
import json
import numpy as np
import pandas as pd
import joblib
from flask import Flask, request, jsonify
from dotenv import load_dotenv

# ── Load environment variables from .env ───────────────────────────────────
BASE_DIR = os.path.dirname(os.path.abspath(__file__))
load_dotenv(os.path.join(BASE_DIR, "..", ".env"))   # root .env
PROD_DIR    = os.path.join(BASE_DIR, "production")
META_PATH   = os.path.join(PROD_DIR, "metadata.json")
REG_PATH    = os.path.join(PROD_DIR, "reg_model.pkl")
CLS_PATH    = os.path.join(PROD_DIR, "cls_model.pkl")
SCALER_PATH = os.path.join(PROD_DIR, "scaler.pkl")

# ── Load artefacts at startup ──────────────────────────────────────────────
with open(META_PATH) as f:
    META = json.load(f)

FEATURE_COLS      = META["feature_columns"]
CRITICAL_RUL_H    = META["critical_threshold_h"]       # 24.0
SAFETY_MARGIN_H   = META["safety_margin_h"]            # 2.0
OPT_THRESHOLD     = META["optimal_cls_threshold"]      # 0.5994

REG_MODEL = joblib.load(REG_PATH)
CLS_MODEL = joblib.load(CLS_PATH)
SCALER    = joblib.load(SCALER_PATH)

# ── Config from environment ────────────────────────────────────────────────
PORT  = int(os.getenv("XMODEL_API_PORT", 5001))
DEBUG = os.getenv("XMODEL_DEBUG", "false").lower() == "true"
CLS_MODEL = joblib.load(CLS_PATH)
SCALER    = joblib.load(SCALER_PATH)

# Raw sensor columns the user must send
RAW_SENSORS = [
    "Motor_Temperature", "Battery_Temperature", "Motor_Vibration",
    "SoH", "Power_Consumption", "Load_Weight",
    "Motor_Torque", "Brake_Pad_Wear",
]

# Minimum rows needed to compute 24-hour rolling window (96 × 15-min steps)
MIN_ROWS = 96

app = Flask(__name__)


# ── Feature engineering (mirrors ev_rul_pipeline.py exactly) ──────────────
DEGRADING_SENSORS = [
    "Motor_Temperature", "Battery_Temperature",
    "Motor_Vibration", "SoH", "Brake_Pad_Wear",
]
ALL_SENSORS = DEGRADING_SENSORS + ["Power_Consumption", "Motor_Torque"]
ROLLING_WINDOWS = {"1h": 4, "6h": 24, "24h": 96}


def engineer_features(df: pd.DataFrame) -> pd.DataFrame:
    """
    Accepts a DataFrame of raw sensor readings sorted by Timestamp.
    Returns a single-row DataFrame of engineered features for the LAST row.
    Requires at least MIN_ROWS (96) rows.
    """
    df = df.sort_values("Timestamp").reset_index(drop=True)

    # elapsed_hours from first reading
    df["elapsed_hours"] = (
        (df["Timestamp"] - df["Timestamp"].iloc[0]).dt.total_seconds() / 3600
    )

    # Rolling statistics (shift=1 so last row uses only past data)
    for wname, steps in ROLLING_WINDOWS.items():
        for s in ALL_SENSORS:
            base = df[s].rolling(steps, min_periods=steps)
            df[f"{s}_mean_{wname}"] = base.mean().shift(1)
            df[f"{s}_std_{wname}"]  = base.std().shift(1).fillna(0)
            df[f"{s}_max_{wname}"]  = base.max().shift(1)

    # Rate-of-change
    for s in DEGRADING_SENSORS:
        df[f"{s}_roc_1h"] = df[s].diff(4).fillna(0)
        df[f"{s}_roc_6h"] = df[s].diff(24).fillna(0)

    # Stress indicators
    df["motor_temp_stress"]   = np.maximum(0, df["Motor_Temperature"] - 65)
    df["battery_temp_stress"] = np.maximum(0, df["Battery_Temperature"] - 40)
    df["vibration_stress"]    = np.maximum(0, df["Motor_Vibration"] - 0.8)

    # Interactions
    df["temp_vib_interaction"] = df["Motor_Temperature"] * df["Motor_Vibration"]
    df["soh_wear_interaction"]  = df["SoH"] * df["Brake_Pad_Wear"]

    # Return only the last row, with exactly the trained feature columns
    last_row = df.iloc[[-1]][FEATURE_COLS]
    return last_row


# ── Routes ─────────────────────────────────────────────────────────────────

@app.route("/health", methods=["GET"])
def health():
    return jsonify({
        "status": "ok",
        "model_version": META.get("pipeline_version", "1.0.0"),
        "features_expected": len(FEATURE_COLS),
        "critical_threshold_h": CRITICAL_RUL_H,
    })


@app.route("/predict", methods=["POST"])
def predict():
    """
    Expected JSON body:
    {
        "vehicle_id": "V_0001",          -- optional, echoed back
        "readings": [
            {
                "Timestamp":          "2020-01-01 00:00:00",
                "Motor_Temperature":  68.5,
                "Battery_Temperature": 42.1,
                "Motor_Vibration":    1.12,
                "SoH":                0.76,
                "Power_Consumption":  151.3,
                "Load_Weight":        850,
                "Motor_Torque":       198.4,
                "Brake_Pad_Wear":     0.61
            },
            ... (at least 96 readings, one per 15-min interval)
        ]
    }
    """
    body = request.get_json(force=True)

    # ── Validate structure ─────────────────────────────────────
    if "readings" not in body:
        return jsonify({"error": "'readings' key missing from request body"}), 400

    readings = body["readings"]
    if len(readings) < MIN_ROWS:
        return jsonify({
            "error": f"Need at least {MIN_ROWS} readings (24h of 15-min data). "
                     f"Got {len(readings)}."
        }), 400

    # ── Validate each reading has required sensors ─────────────
    missing_keys = [k for k in RAW_SENSORS + ["Timestamp"]
                    if k not in readings[0]]
    if missing_keys:
        return jsonify({
            "error": f"Missing keys in readings: {missing_keys}"
        }), 400

    # ── Build DataFrame ────────────────────────────────────────
    try:
        df = pd.DataFrame(readings)
        df["Timestamp"] = pd.to_datetime(df["Timestamp"])
        for col in RAW_SENSORS:
            df[col] = pd.to_numeric(df[col], errors="coerce")

        if df[RAW_SENSORS].isnull().any().any():
            bad = df[RAW_SENSORS].isnull().any()
            return jsonify({
                "error": f"Non-numeric values found in: {bad[bad].index.tolist()}"
            }), 400

    except Exception as e:
        return jsonify({"error": f"Failed to parse readings: {str(e)}"}), 400

    # ── Feature engineering ────────────────────────────────────
    try:
        features_df = engineer_features(df)
    except Exception as e:
        return jsonify({"error": f"Feature engineering failed: {str(e)}"}), 500

    if features_df.isnull().any().any():
        return jsonify({
            "error": "NaN values in engineered features. "
                     "Ensure readings span at least 24h continuously."
        }), 400

    # ── Scale & predict ────────────────────────────────────────
    X = SCALER.transform(features_df)

    rul_pred   = float(np.maximum(REG_MODEL.predict(X)[0], 0.0))
    fail_prob  = float(CLS_MODEL.predict_proba(X)[0][1])
    is_critical = bool(fail_prob >= OPT_THRESHOLD)

    # Apply safety margin for critical cases
    rul_conservative = max(rul_pred - SAFETY_MARGIN_H, 0.0) if is_critical else rul_pred
    alert = is_critical or (rul_conservative <= CRITICAL_RUL_H)

    # ── Build response ─────────────────────────────────────────
    response = {
        "vehicle_id"            : body.get("vehicle_id", "unknown"),
        "rul_predicted_hours"   : round(rul_pred, 2),
        "rul_conservative_hours": round(rul_conservative, 2),
        "failure_probability"   : round(fail_prob, 4),
        "is_critical"           : is_critical,
        "maintenance_alert"     : alert,
        "alert_message"         : (
            f"ALERT: Predicted RUL {rul_conservative:.1f}h — schedule maintenance now."
            if alert else
            f"OK: Predicted RUL {rul_pred:.1f}h — no immediate action required."
        ),
        "thresholds_used": {
            "critical_rul_h"    : CRITICAL_RUL_H,
            "cls_threshold"     : round(OPT_THRESHOLD, 4),
            "safety_margin_h"   : SAFETY_MARGIN_H,
        },
    }
    return jsonify(response), 200


@app.route("/predict/single", methods=["POST"])
def predict_single():
    """
    Quick-test endpoint — accepts ONE reading and pads history internally.
    NOT for production use. Use /predict with full history for real predictions.

    Body:
    {
        "Timestamp":           "2020-01-03 10:00:00",
        "Motor_Temperature":   63.0,
        "Battery_Temperature": 39.3,
        "Motor_Vibration":     0.69,
        "SoH":                 0.39,
        "Power_Consumption":   147.3,
        "Load_Weight":         874,
        "Motor_Torque":        198.8,
        "Brake_Pad_Wear":      0.52
    }
    """
    reading = request.get_json(force=True)

    # Validate keys
    missing = [k for k in RAW_SENSORS + ["Timestamp"] if k not in reading]
    if missing:
        return jsonify({"error": f"Missing keys: {missing}"}), 400

    try:
        anchor_ts = pd.to_datetime(reading["Timestamp"])
        vals = {k: float(reading[k]) if k != "Load_Weight"
                else int(reading[k]) for k in RAW_SENSORS}
    except Exception as e:
        return jsonify({"error": f"Parse error: {str(e)}"}), 400

    # Build MIN_ROWS rows of history by back-filling from the anchor reading
    # with tiny noise — enough for rolling windows to compute without distorting
    timestamps = pd.date_range(
        end=anchor_ts, periods=MIN_ROWS, freq="15min"
    )
    np.random.seed(0)
    rows = []
    for ts in timestamps:
        row: dict[str, float | int | pd.Timestamp] = {"Timestamp": ts}
        for k in RAW_SENSORS:
            noise = np.random.normal(0, abs(vals[k]) * 0.001 + 0.01)
            row[k] = float(vals[k] + noise) if k != "Load_Weight" else int(vals[k])
        rows.append(row)
    # Last row is the actual reading (no noise)
    rows[-1] = {"Timestamp": anchor_ts, **vals}

    df = pd.DataFrame(rows)
    df["Timestamp"] = pd.to_datetime(df["Timestamp"])

    try:
        features_df = engineer_features(df)
    except Exception as e:
        return jsonify({"error": f"Feature engineering failed: {str(e)}"}), 500

    X = SCALER.transform(features_df)
    rul_pred    = float(np.maximum(REG_MODEL.predict(X)[0], 0.0))
    fail_prob   = float(CLS_MODEL.predict_proba(X)[0][1])
    is_critical = bool(fail_prob >= OPT_THRESHOLD)
    rul_cons    = max(rul_pred - SAFETY_MARGIN_H, 0.0) if is_critical else rul_pred
    alert       = is_critical or (rul_cons <= CRITICAL_RUL_H)

    return jsonify({
        "vehicle_id"            : reading.get("vehicle_id", "unknown"),
        "rul_predicted_hours"   : round(rul_pred, 2),
        "rul_conservative_hours": round(rul_cons, 2),
        "failure_probability"   : round(fail_prob, 4),
        "is_critical"           : is_critical,
        "maintenance_alert"     : alert,
        "alert_message"         : (
            f"ALERT: Predicted RUL {rul_cons:.1f}h — schedule maintenance now."
            if alert else
            f"OK: Predicted RUL {rul_pred:.1f}h — no immediate action required."
        ),
        "note": "Single-reading mode — history padded with anchor values. Use /predict for accurate results."
    }), 200



if __name__ == "__main__":
    app.run(debug=DEBUG, port=PORT)
