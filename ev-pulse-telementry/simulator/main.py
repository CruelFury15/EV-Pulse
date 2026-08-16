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


def mqtt_host_port(broker: str) -> tuple[str, int]:
    stripped = broker.replace("tcp://", "")
    host, _, port = stripped.partition(":")
    return host or "localhost", int(port or 1883)


def next_state(state: ScooterState, tick: int) -> ScooterState:
    ride_wave = math.sin(tick / 8)
    load = random.uniform(0.85, 1.25)
    motor_rpm = max(250, state.motor_rpm + random.uniform(-90, 120) + 80 * ride_wave)
    battery_temp_c = max(22, state.battery_temp_c + 0.018 * load * motor_rpm / 100 - random.uniform(0.02, 0.12))
    battery_voltage = max(42, state.battery_voltage - random.uniform(0.002, 0.012) * load)
    odometer_km = state.odometer_km + motor_rpm / 60000
    return ScooterState(state.scooter_id, battery_voltage, battery_temp_c, motor_rpm, odometer_km)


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

    broker = os.getenv("MQTT_BROKER", "tcp://localhost:1883")
    topic_prefix = os.getenv("MQTT_PUBLISH_TOPIC_PREFIX", "evpulse/telemetry")
    host, port = mqtt_host_port(broker)

    client = mqtt.Client(mqtt.CallbackAPIVersion.VERSION2, client_id=f"evpulse-simulator-{random.randint(1000, 9999)}")
    client.connect(host, port, keepalive=30)
    client.loop_start()

    states = [
        ScooterState(f"SC-{idx + 1:03}", random.uniform(51.5, 54.2), random.uniform(29, 37), random.uniform(650, 1250))
        for idx in range(args.scooters)
    ]

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    tick = 0
    while RUNNING:
        for index, state in enumerate(states):
            states[index] = next_state(state, tick)
            message = payload(states[index])
            topic = f"{topic_prefix}/{state.scooter_id}"
            client.publish(topic, json.dumps(message), qos=1)
            print(f"{topic} {message}", flush=True)
        tick += 1
        time.sleep(args.interval)

    client.loop_stop()
    client.disconnect()


if __name__ == "__main__":
    main()
