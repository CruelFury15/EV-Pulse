"""
EV Predictive Maintenance — Flask API
======================================
POST /predict        — raw sensor readings → RUL prediction + alert
POST /predict/single — single reading quick test
GET  /health         — liveness check
"""

import os
import json
import hmac
import ipaddress
import numpy as np
import pandas as pd
import joblib
from flask import Flask, request, jsonify
from werkzeug.exceptions import RequestEntityTooLarge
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
APP_ENV = os.getenv("APP_ENV", "development").strip().lower()
if APP_ENV not in {"development", "production"}:
    raise RuntimeError("APP_ENV must be development or production")

HOST = os.getenv("XMODEL_API_HOST", "127.0.0.1").strip()
try:
    PORT = int(os.getenv("XMODEL_API_PORT", 5001))
except (TypeError, ValueError) as exc:
    raise RuntimeError("XMODEL_API_PORT must be an integer") from exc
debug_setting = os.getenv("XMODEL_DEBUG", "false").strip().lower()
if debug_setting not in {"true", "false"}:
    raise RuntimeError("XMODEL_DEBUG must be true or false")
DEBUG = debug_setting == "true"
API_TOKEN = os.getenv("XMODEL_API_TOKEN", "")
if PORT < 1 or PORT > 65535:
    raise RuntimeError("XMODEL_API_PORT must be between 1 and 65535")

try:
    IS_LOOPBACK_HOST = HOST.lower() == "localhost" or ipaddress.ip_address(
        HOST.strip("[]")
    ).is_loopback
except ValueError:
    IS_LOOPBACK_HOST = False

AUTH_REQUIRED = APP_ENV == "production" or not IS_LOOPBACK_HOST or bool(API_TOKEN)
if AUTH_REQUIRED and not API_TOKEN:
    raise RuntimeError("XMODEL_API_TOKEN is required for network or production access")
if APP_ENV == "production" and DEBUG:
    raise RuntimeError("XMODEL_DEBUG must be false in production")
if DEBUG and not IS_LOOPBACK_HOST:
    raise RuntimeError("XMODEL_DEBUG is only allowed on a loopback host")
if API_TOKEN and len(API_TOKEN) < 16:
    raise RuntimeError("XMODEL_API_TOKEN must contain at least 16 characters")
if API_TOKEN and (
    not API_TOKEN.isascii()
    or any(ord(character) < 33 or ord(character) > 126 for character in API_TOKEN)
):
    raise RuntimeError("XMODEL_API_TOKEN must contain printable ASCII characters only")
if APP_ENV == "production" and len(API_TOKEN) < 32:
    raise RuntimeError("XMODEL_API_TOKEN must contain at least 32 characters in production")
if APP_ENV == "production" and API_TOKEN.lower().startswith(
    ("your_", "change_me", "replace_me", "placeholder")
):
    raise RuntimeError("XMODEL_API_TOKEN must not be a placeholder in production")

CLS_MODEL = joblib.load(CLS_PATH)
SCALER    = joblib.load(SCALER_PATH)

# Raw sensor columns the user must send
RAW_SENSORS = [
    "Motor_Temperature", "Battery_Temperature", "Motor_Vibration",
    "SoH", "Power_Consumption", "Load_Weight",
    "Motor_Torque", "Brake_Pad_Wear",
]
SENSOR_BOUNDS = {
    "Motor_Temperature": (33.86, 82.30),
    "Battery_Temperature": (26.70, 48.99),
    "Motor_Vibration": (0.00, 1.7999),
    "SoH": (0.6806, 1.00),
    "Power_Consumption": (63.65, 241.92),
    "Load_Weight": (500, 1499),
    "Motor_Torque": (77.19, 334.98),
    "Brake_Pad_Wear": (0.5213, 0.9776),
}

# A shifted 96-reading window requires one additional current reading.
MIN_ROWS = 97


def sensor_values_are_valid(values) -> bool:
    for name, value in zip(RAW_SENSORS, values):
        lower, upper = SENSOR_BOUNDS[name]
        try:
            numeric_value = float(value)
        except (TypeError, ValueError, OverflowError):
            return False
        if (
            not np.isfinite(numeric_value)
            or numeric_value < lower
            or numeric_value > upper
        ):
            return False
    return True


app = Flask(__name__)
app.config.update(
    MAX_CONTENT_LENGTH=1 * 1024 * 1024,
    XMODEL_API_TOKEN=API_TOKEN,
    XMODEL_AUTH_REQUIRED=AUTH_REQUIRED,
)


@app.before_request
def authenticate_prediction_requests():
    if request.endpoint not in {"predict", "predict_single"}:
        return None
    if not app.config["XMODEL_AUTH_REQUIRED"]:
        return None

    scheme, separator, supplied_token = request.headers.get(
        "Authorization", ""
    ).partition(" ")
    expected_token = app.config["XMODEL_API_TOKEN"]
    try:
        token_matches = hmac.compare_digest(
            supplied_token.encode("ascii"),
            expected_token.encode("ascii"),
        )
    except UnicodeEncodeError:
        token_matches = False
    if not separator or scheme.lower() != "bearer" or not token_matches:
        return jsonify({"error": "unauthorized"}), 401
    return None


@app.errorhandler(RequestEntityTooLarge)
def request_too_large(_error):
    return jsonify({"error": "request body too large"}), 413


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
    Requires at least MIN_ROWS (97) rows.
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
    return jsonify({"status": "ok"})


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
            ... (at least 97 readings, one per 15-min interval)
        ]
    }
    """
    body = request.get_json(silent=True)
    if not isinstance(body, dict):
        return jsonify({"error": "request body must be a JSON object"}), 400

    # ── Validate structure ─────────────────────────────────────
    if "readings" not in body:
        return jsonify({"error": "'readings' key missing from request body"}), 400

    readings = body["readings"]
    if not isinstance(readings, list) or any(
        not isinstance(reading, dict) for reading in readings
    ):
        return jsonify({"error": "'readings' must be a list of objects"}), 400
    if len(readings) < MIN_ROWS:
        return jsonify({
            "error": f"Need at least {MIN_ROWS} readings (24h of 15-min data). "
                     f"Got {len(readings)}."
        }), 400

    # ── Validate each reading has required sensors ─────────────
    missing_keys = [
        key
        for key in RAW_SENSORS + ["Timestamp"]
        if any(key not in reading for reading in readings)
    ]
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

    except Exception:
        return jsonify({"error": "failed to parse readings"}), 400

    if not all(
        sensor_values_are_valid(values)
        for values in df[RAW_SENSORS].to_numpy(dtype=float)
    ):
        return jsonify({
            "error": "sensor values must be finite and within supported ranges"
        }), 400

    # ── Feature engineering ────────────────────────────────────
    try:
        features_df = engineer_features(df)
    except Exception:
        app.logger.error("XModel feature engineering failed")
        return jsonify({"error": "feature engineering failed"}), 500

    if features_df.isnull().any().any():
        return jsonify({
            "error": "NaN values in engineered features. "
                     "Ensure readings span at least 24h continuously."
        }), 400

    # ── Scale & predict ────────────────────────────────────────
    try:
        X = SCALER.transform(features_df)
        rul_pred = float(np.maximum(REG_MODEL.predict(X)[0], 0.0))
        fail_prob = float(CLS_MODEL.predict_proba(X)[0][1])
        is_critical = bool(fail_prob >= OPT_THRESHOLD)
    except Exception:
        app.logger.error("XModel prediction failed")
        return jsonify({"error": "prediction failed"}), 500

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
    reading = request.get_json(silent=True)
    if not isinstance(reading, dict):
        return jsonify({"error": "request body must be a JSON object"}), 400

    # Validate keys
    missing = [k for k in RAW_SENSORS + ["Timestamp"] if k not in reading]
    if missing:
        return jsonify({"error": f"Missing keys: {missing}"}), 400

    try:
        anchor_ts = pd.to_datetime(reading["Timestamp"])
        vals = {k: float(reading[k]) if k != "Load_Weight"
                else int(reading[k]) for k in RAW_SENSORS}
    except Exception:
        return jsonify({"error": "failed to parse reading"}), 400
    if pd.isna(anchor_ts):
        return jsonify({"error": "Timestamp must be valid"}), 400
    if not sensor_values_are_valid([vals[key] for key in RAW_SENSORS]):
        return jsonify({
            "error": "sensor values must be finite and within supported ranges"
        }), 400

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
    except Exception:
        app.logger.error("XModel feature engineering failed")
        return jsonify({"error": "feature engineering failed"}), 500

    try:
        X = SCALER.transform(features_df)
        rul_pred = float(np.maximum(REG_MODEL.predict(X)[0], 0.0))
        fail_prob = float(CLS_MODEL.predict_proba(X)[0][1])
        is_critical = bool(fail_prob >= OPT_THRESHOLD)
    except Exception:
        app.logger.error("XModel prediction failed")
        return jsonify({"error": "prediction failed"}), 500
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
    if APP_ENV == "production":
        raise SystemExit(
            "The Flask development server is disabled in production; "
            "serve app:app with a production WSGI server"
        )
    app.run(host=HOST, debug=DEBUG, port=PORT)
