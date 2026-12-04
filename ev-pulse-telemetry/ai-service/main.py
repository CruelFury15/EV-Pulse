import json
import os
from pathlib import Path

import joblib
import numpy as np
import pandas as pd
from dotenv import load_dotenv
from flask import Flask, jsonify, request


BASE_DIR = Path(__file__).resolve().parent
REPO_DIR = BASE_DIR.parents[1]
XMODEL_PROD_DIR = REPO_DIR / "XModel" / "production"
META_PATH = XMODEL_PROD_DIR / "metadata.json"
REG_PATH = XMODEL_PROD_DIR / "reg_model.pkl"
CLS_PATH = XMODEL_PROD_DIR / "cls_model.pkl"
SCALER_PATH = XMODEL_PROD_DIR / "scaler.pkl"

load_dotenv(REPO_DIR / ".env")

RAW_SENSORS = [
    "Motor_Temperature",
    "Battery_Temperature",
    "Motor_Vibration",
    "SoH",
    "Power_Consumption",
    "Load_Weight",
    "Motor_Torque",
    "Brake_Pad_Wear",
]
DEGRADING_SENSORS = [
    "Motor_Temperature",
    "Battery_Temperature",
    "Motor_Vibration",
    "SoH",
    "Brake_Pad_Wear",
]
ALL_SENSORS = DEGRADING_SENSORS + ["Power_Consumption", "Motor_Torque"]
ROLLING_WINDOWS = {"1h": 4, "6h": 24, "24h": 96}
MIN_ROWS = 96

PORT = int(os.getenv("EVPULSE_AI_PORT", os.getenv("XMODEL_API_PORT", "8000")))
DEBUG = os.getenv("EVPULSE_AI_DEBUG", os.getenv("XMODEL_DEBUG", "false")).lower() == "true"

with META_PATH.open() as file:
    META = json.load(file)

FEATURE_COLS = META["feature_columns"]
CRITICAL_RUL_H = float(META["critical_threshold_h"])
SAFETY_MARGIN_H = float(META["safety_margin_h"])
OPT_THRESHOLD = float(META["optimal_cls_threshold"])

REG_MODEL = joblib.load(REG_PATH)
CLS_MODEL = joblib.load(CLS_PATH)
SCALER = joblib.load(SCALER_PATH)

app = Flask(__name__)


def readings_to_dataframe(readings: list[dict]) -> pd.DataFrame:
    missing = [key for key in RAW_SENSORS + ["Timestamp"] if key not in readings[0]]
    if missing:
        raise ValueError(f"Missing keys in readings: {missing}")

    df = pd.DataFrame(readings)
    df["Timestamp"] = pd.to_datetime(df["Timestamp"])

    for col in RAW_SENSORS:
        df[col] = pd.to_numeric(df[col], errors="coerce")

    if df[RAW_SENSORS].isnull().any().any():
        bad = df[RAW_SENSORS].isnull().any()
        raise ValueError(f"Non-numeric values found in: {bad[bad].index.tolist()}")

    return df


def engineer_features(df: pd.DataFrame) -> pd.DataFrame:
    df = df.sort_values("Timestamp").reset_index(drop=True)
    df["elapsed_hours"] = (
        (df["Timestamp"] - df["Timestamp"].iloc[0]).dt.total_seconds() / 3600
    )

    for window_name, steps in ROLLING_WINDOWS.items():
        for sensor in ALL_SENSORS:
            base = df[sensor].rolling(steps, min_periods=steps)
            df[f"{sensor}_mean_{window_name}"] = base.mean().shift(1)
            df[f"{sensor}_std_{window_name}"] = base.std().shift(1).fillna(0)
            df[f"{sensor}_max_{window_name}"] = base.max().shift(1)

    for sensor in DEGRADING_SENSORS:
        df[f"{sensor}_roc_1h"] = df[sensor].diff(4).fillna(0)
        df[f"{sensor}_roc_6h"] = df[sensor].diff(24).fillna(0)

    df["motor_temp_stress"] = np.maximum(0, df["Motor_Temperature"] - 65)
    df["battery_temp_stress"] = np.maximum(0, df["Battery_Temperature"] - 40)
    df["vibration_stress"] = np.maximum(0, df["Motor_Vibration"] - 0.8)
    df["temp_vib_interaction"] = df["Motor_Temperature"] * df["Motor_Vibration"]
    df["soh_wear_interaction"] = df["SoH"] * df["Brake_Pad_Wear"]

    return df.iloc[[-1]][FEATURE_COLS]


def make_prediction(vehicle_id: str, readings: list[dict], note: str | None = None) -> tuple[dict, int]:
    if len(readings) < MIN_ROWS:
        return {
            "error": f"Need at least {MIN_ROWS} readings (24h of 15-min data). Got {len(readings)}."
        }, 400

    try:
        df = readings_to_dataframe(readings)
        features_df = engineer_features(df)
    except ValueError as exc:
        return {"error": str(exc)}, 400
    except Exception as exc:
        return {"error": f"Feature engineering failed: {exc}"}, 500

    if features_df.isnull().any().any():
        return {
            "error": "NaN values in engineered features. Ensure readings span at least 24h continuously."
        }, 400

    X = SCALER.transform(features_df)
    rul_pred = float(np.maximum(REG_MODEL.predict(X)[0], 0.0))
    fail_prob = float(CLS_MODEL.predict_proba(X)[0][1])
    is_critical = bool(fail_prob >= OPT_THRESHOLD)
    rul_conservative = max(rul_pred - SAFETY_MARGIN_H, 0.0) if is_critical else rul_pred
    alert = is_critical or (rul_conservative <= CRITICAL_RUL_H)

    response = {
        "vehicle_id": vehicle_id,
        "rul_predicted_hours": round(rul_pred, 2),
        "rul_conservative_hours": round(rul_conservative, 2),
        "failure_probability": round(fail_prob, 4),
        "is_critical": is_critical,
        "maintenance_alert": alert,
        "alert_message": (
            f"ALERT: Predicted RUL {rul_conservative:.1f}h - schedule maintenance now."
            if alert
            else f"OK: Predicted RUL {rul_pred:.1f}h - no immediate action required."
        ),
        "thresholds_used": {
            "critical_rul_h": CRITICAL_RUL_H,
            "cls_threshold": round(OPT_THRESHOLD, 4),
            "safety_margin_h": SAFETY_MARGIN_H,
        },
    }

    if note:
        response["note"] = note

    return response, 200


def padded_history(reading: dict) -> list[dict]:
    anchor_ts = pd.to_datetime(reading["Timestamp"])
    vals = {key: float(reading[key]) for key in RAW_SENSORS}
    timestamps = pd.date_range(end=anchor_ts, periods=MIN_ROWS, freq="15min")

    np.random.seed(0)
    rows = []
    for timestamp in timestamps:
        row = {"Timestamp": timestamp}
        for key in RAW_SENSORS:
            noise = np.random.normal(0, abs(vals[key]) * 0.001 + 0.01)
            row[key] = vals[key] + noise if key != "Load_Weight" else vals[key]
        rows.append(row)

    rows[-1] = {"Timestamp": anchor_ts, **vals}
    return rows


@app.route("/health", methods=["GET"])
def health():
    return jsonify({
        "status": "ok",
        "model_source": str(XMODEL_PROD_DIR),
        "model_version": META.get("pipeline_version", "1.0.0"),
        "model_type": "XGBoost regressor + XGBoost classifier",
        "features_expected": len(FEATURE_COLS),
        "critical_threshold_h": CRITICAL_RUL_H,
    })


@app.route("/predict", methods=["POST"])
def predict():
    body = request.get_json(force=True)

    if "readings" not in body:
        return jsonify({"error": "'readings' key missing from request body"}), 400

    response, status_code = make_prediction(
        body.get("vehicle_id", "unknown"),
        body["readings"],
    )
    return jsonify(response), status_code


@app.route("/predict/single", methods=["POST"])
def predict_single():
    reading = request.get_json(force=True)
    missing = [key for key in RAW_SENSORS + ["Timestamp"] if key not in reading]
    if missing:
        return jsonify({"error": f"Missing keys: {missing}"}), 400

    response, status_code = make_prediction(
        reading.get("vehicle_id", "unknown"),
        padded_history(reading),
        note="Single-reading mode - history padded with anchor values. Use /predict for accurate results.",
    )
    return jsonify(response), status_code


if __name__ == "__main__":
    app.run(debug=DEBUG, port=PORT)
