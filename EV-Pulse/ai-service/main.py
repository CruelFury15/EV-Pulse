import os
from pathlib import Path

import joblib
from dotenv import load_dotenv
from fastapi import FastAPI

from schemas import PredictionOutput, TelemetryInput


load_dotenv("../.env")

MODEL_PATH = Path(__file__).parent / "model" / "rul_model.joblib"
RUL_WARNING_PERCENT = float(os.getenv("RUL_WARNING_PERCENT", "15"))

app = FastAPI(title="EV Pulse AI Service", version="0.1.0")
model = joblib.load(MODEL_PATH) if MODEL_PATH.exists() else None


def heuristic_rul(data: TelemetryInput) -> float:
    temp_stress = max(0, data.battery_temp_c - 35) * 1.8
    voltage_stress = max(0, 50 - data.battery_voltage) * 4.2
    rpm_stress = max(0, data.motor_rpm - 1400) / 55
    distance_stress = data.odometer_km / 120
    return max(0, min(100, 100 - temp_stress - voltage_stress - rpm_stress - distance_stress))


def status_for(rul_percent: float) -> str:
    if rul_percent <= RUL_WARNING_PERCENT:
        return "urgent"
    if rul_percent <= 35:
        return "warning"
    return "nominal"


@app.get("/health")
def health() -> dict[str, str]:
    return {"status": "ok"}


@app.post("/predict", response_model=PredictionOutput)
def predict(data: TelemetryInput) -> PredictionOutput:
    if model:
        features = [[data.battery_temp_c, data.battery_voltage, data.motor_rpm, data.odometer_km]]
        rul_percent = float(model.predict(features)[0])
    else:
        rul_percent = heuristic_rul(data)

    rul_percent = round(max(0, min(100, rul_percent)), 2)
    failure_probability = round(1 - (rul_percent / 100), 4)
    return PredictionOutput(
        scooter_id=data.scooter_id,
        rul_percent=rul_percent,
        failure_probability=failure_probability,
        status=status_for(rul_percent),
    )

