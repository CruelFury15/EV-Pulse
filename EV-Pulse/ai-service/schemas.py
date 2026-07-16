from datetime import datetime

from pydantic import BaseModel, Field


class TelemetryInput(BaseModel):
    scooter_id: str = Field(min_length=1)
    timestamp: datetime
    battery_temp_c: float
    battery_voltage: float
    motor_rpm: float
    odometer_km: float = 0


class PredictionOutput(BaseModel):
    scooter_id: str
    rul_percent: float
    failure_probability: float
    status: str

