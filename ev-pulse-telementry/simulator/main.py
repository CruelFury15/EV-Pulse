import argparse
import json
import math
import os
import random
import signal
import time
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path

from dotenv import load_dotenv
from paho.mqtt import client as mqtt


REPO_DIR = Path(__file__).resolve().parents[2]
load_dotenv(REPO_DIR / ".env")
RUNNING = True
STATE_FILE = Path(__file__).resolve().parent / "state" / "scooter_state.json"
STATE_SAVE_INTERVAL = 10  # seconds

@dataclass
class ScooterState:
    scooter_id: str
    battery_voltage: float
    battery_temp_c: float
    motor_rpm: float
    odometer_km: float = 0.0


def stop(_: int, __: object) -> None:
    global RUNNING
    RUNNING = False

def load_scooter_state() -> dict[str, float]:
    if not STATE_FILE.exists():
        return {}

    try:
        with STATE_FILE.open("r", encoding="utf-8-sig") as file:
            data = json.load(file)

        if not isinstance(data, dict):
            raise ValueError("Invalid scooter state format")

        odometers = {}

        for scooter_id, values in data.items():
            if not isinstance(values, dict):
                continue

            odometer = values.get("odometer_km")

            if (
                isinstance(odometer, (int, float))
                and math.isfinite(odometer)
                and odometer >= 0
            ):
                odometers[scooter_id] = float(odometer)

        return odometers

    except (OSError, json.JSONDecodeError, ValueError) as exc:
        raise RuntimeError(
            f"Failed to load scooter state from {STATE_FILE}: {exc}"
        ) from exc


def save_scooter_state(states: list[ScooterState]) -> None:
    STATE_FILE.parent.mkdir(parents=True, exist_ok=True)

    data = {
        state.scooter_id: {
            "odometer_km": round(state.odometer_km, 3)
        }
        for state in states
    }

    temp_file = STATE_FILE.with_suffix(".tmp")

    try:
        with temp_file.open("w", encoding="utf-8") as file:
            json.dump(data, file, indent=4)
            file.flush()
            os.fsync(file.fileno())

        os.replace(temp_file, STATE_FILE)

    except OSError:
        temp_file.unlink(missing_ok=True)
        raise

def mqtt_host_port(broker: str) -> tuple[str, int]:
    stripped = broker.replace("tcp://", "")
    host, _, port = stripped.partition(":")
    return host or "localhost", int(port or 1883)


def next_state(
    state: ScooterState,
    tick: int,
    dt: float,
) -> ScooterState:
    # Validate elapsed simulation time.
    if dt <= 0:
        raise ValueError("dt must be greater than zero")

    # Smoothly varying motor load with bounded RPM.
    ride_wave = math.sin(tick / 8)
    target_rpm = 1800 + 700 * ride_wave

    motor_rpm = state.motor_rpm + (
        (target_rpm - state.motor_rpm) * 0.15
        + random.uniform(-60, 60)
    )
    motor_rpm = max(0, min(4500, motor_rpm))

    # Battery temperature: load-based heating and ambient cooling.
    ambient_temp = 28.0
    load_factor = motor_rpm / 4500

    heating = 0.025 * load_factor
    cooling = 0.008 * (state.battery_temp_c - ambient_temp)

    battery_temp_c = state.battery_temp_c + (
        heating - cooling
    ) * dt

    battery_temp_c = max(ambient_temp, min(65, battery_temp_c))

    # Gradual voltage reduction under simulated load.
    load = random.uniform(0.85, 1.25)

    battery_voltage = state.battery_voltage - (
        random.uniform(0.0005, 0.0015) * load * dt
    )
    battery_voltage = max(42, battery_voltage)

    # Estimate vehicle speed and update cumulative distance.
    speed_kmh = motor_rpm * 0.012
    odometer_km = state.odometer_km + (
        speed_kmh * dt / 3600
    )

    return ScooterState(
        scooter_id=state.scooter_id,
        battery_voltage=battery_voltage,
        battery_temp_c=battery_temp_c,
        motor_rpm=motor_rpm,
        odometer_km=odometer_km,
    )

def payload(state: ScooterState) -> dict[str, object]:
    return {
        "scooter_id": state.scooter_id,
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "battery_temp_c": round(state.battery_temp_c, 2),
        "battery_voltage": round(state.battery_voltage, 2),
        "motor_rpm": round(state.motor_rpm, 2),
        "odometer_km": round(state.odometer_km, 3),
    }


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--scooters", type=int, default=5)
    parser.add_argument("--interval", type=float, default=1.0)

    args = parser.parse_args()

    # Validate simulator configuration.
    if args.interval <= 0:
        parser.error("--interval must be greater than zero")

    if args.scooters <= 0:
        parser.error("--scooters must be greater than zero")

    broker = os.getenv("MQTT_BROKER", "tcp://localhost:1883")
    topic_prefix = os.getenv("MQTT_PUBLISH_TOPIC_PREFIX", "evpulse/telemetry")
    host, port = mqtt_host_port(broker)

    client = mqtt.Client(mqtt.CallbackAPIVersion.VERSION2, client_id=f"evpulse-simulator-{random.randint(1000, 9999)}")
    client.connect(host, port, keepalive=30)
    client.loop_start()
    saved_odometers = load_scooter_state()
    states = [
        ScooterState(
            scooter_id=f"SC-{idx + 1:03}",
            battery_voltage=random.uniform(51.5, 54.2),
            battery_temp_c=random.uniform(29, 37),
            motor_rpm=random.uniform(650, 1250),
            odometer_km=saved_odometers.get(f"SC-{idx + 1:03}", 0.0),
         )
    for idx in range(args.scooters)
    ]

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    tick = 0
    last_save = time.monotonic()

    try:
        while RUNNING:
            for index, state in enumerate(states):
                states[index] = next_state(
                state,
                tick,
                args.interval,
            )

                message = payload(states[index])
                topic = f"{topic_prefix}/{state.scooter_id}"

                client.publish(topic, json.dumps(message), qos=1)
                print(f"{topic} {message}", flush=True)

            tick += 1

        # Periodically persist cumulative odometer values.
            now = time.monotonic()

            if now - last_save >= STATE_SAVE_INTERVAL:
                save_scooter_state(states)
                last_save = now

        # Maintain the configured simulation interval.
            time.sleep(args.interval)

    finally:
        try:
            save_scooter_state(states)
            print("Scooter state persisted successfully.", flush=True)
        finally:
            client.loop_stop()
            client.disconnect()


if __name__ == "__main__":
    main()
