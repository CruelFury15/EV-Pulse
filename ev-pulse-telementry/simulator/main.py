import argparse
import json
import math
import os
import random
import signal
import ssl
import time
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Optional
from urllib.parse import urlparse

from dotenv import load_dotenv
from paho.mqtt import client as mqtt


REPO_DIR = Path(__file__).resolve().parents[2]
load_dotenv(REPO_DIR / ".env")
RUNNING = True
STATE_FILE = Path(__file__).resolve().parent / "state" / "scooter_state.json"
STATE_SAVE_INTERVAL = 10  # seconds
LIFECYCLE_CYCLES = 300
MODEL_CYCLE_DURATION = timedelta(minutes=15)
SIMULATOR_METADATA_KEY = "_simulator"

@dataclass
class ScooterState:
    scooter_id: str
    battery_voltage: float
    battery_temp_c: float
    motor_rpm: float
    odometer_km: float = 0.0
    operating_load: float = 0.5


@dataclass
class SimulationClock:
    model_timestamp: datetime
    lifecycle_cycles: int = 0

    @property
    def lifecycle_progress(self) -> float:
        return min(self.lifecycle_cycles, LIFECYCLE_CYCLES) / LIFECYCLE_CYCLES

    def advance_cycle(self) -> None:
        self.model_timestamp += MODEL_CYCLE_DURATION
        self.lifecycle_cycles += 1


@dataclass
class PersistedSimulatorState:
    odometers: dict[str, float]
    clock: SimulationClock


@dataclass(frozen=True)
class MQTTConfig:
    host: str
    port: int
    username: str
    password: str
    tls_enabled: bool
    ca_cert: Optional[str]
    client_cert: Optional[str]
    client_key: Optional[str]


def stop(_: int, __: object) -> None:
    global RUNNING
    RUNNING = False


def load_scooter_state() -> PersistedSimulatorState:
    if not STATE_FILE.exists():
        return PersistedSimulatorState(
            odometers={},
            clock=SimulationClock(datetime.now(timezone.utc)),
        )

    try:
        with STATE_FILE.open("r", encoding="utf-8-sig") as file:
            data = json.load(file)

        if not isinstance(data, dict):
            raise ValueError("Invalid scooter state format")

        odometers = {}

        for scooter_id, values in data.items():
            if scooter_id == SIMULATOR_METADATA_KEY or not isinstance(values, dict):
                continue

            odometer = values.get("odometer_km")

            if (
                isinstance(odometer, (int, float))
                and math.isfinite(odometer)
                and odometer >= 0
            ):
                odometers[scooter_id] = float(odometer)

        metadata = data.get(SIMULATOR_METADATA_KEY, {})
        if not isinstance(metadata, dict):
            raise ValueError("Invalid simulator metadata format")

        model_timestamp = metadata.get("model_timestamp")
        if model_timestamp is None:
            parsed_model_timestamp = datetime.now(timezone.utc)
        elif isinstance(model_timestamp, str):
            parsed_model_timestamp = datetime.fromisoformat(model_timestamp)
            if parsed_model_timestamp.tzinfo is None:
                raise ValueError("Simulator model_timestamp must include a timezone")
        else:
            raise ValueError("Invalid simulator model_timestamp")

        lifecycle_cycles = metadata.get("lifecycle_cycles", 0)
        if (
            isinstance(lifecycle_cycles, bool)
            or not isinstance(lifecycle_cycles, int)
            or lifecycle_cycles < 0
        ):
            raise ValueError("Invalid simulator lifecycle_cycles")

        return PersistedSimulatorState(
            odometers=odometers,
            clock=SimulationClock(parsed_model_timestamp, lifecycle_cycles),
        )

    except (OSError, json.JSONDecodeError, ValueError) as exc:
        raise RuntimeError(
            f"Failed to load scooter state from {STATE_FILE}: {exc}"
        ) from exc


def save_scooter_state(states: list[ScooterState], clock: SimulationClock) -> None:
    STATE_FILE.parent.mkdir(parents=True, exist_ok=True)

    data = {
        SIMULATOR_METADATA_KEY: {
            "model_timestamp": clock.model_timestamp.isoformat(),
            "lifecycle_cycles": clock.lifecycle_cycles,
        },
    }
    data.update({
        state.scooter_id: {
            "odometer_km": round(state.odometer_km, 3)
        }
        for state in states
    })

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
    parsed = urlparse(broker)
    if (
        parsed.scheme not in {"tcp", "ssl"}
        or not parsed.hostname
        or parsed.username is not None
        or parsed.password is not None
        or parsed.query
        or parsed.fragment
        or parsed.path not in {"", "/"}
    ):
        raise ValueError("MQTT_BROKER must be a tcp:// or ssl:// broker URL without credentials")
    try:
        port = parsed.port
    except ValueError as exc:
        raise ValueError("MQTT_BROKER has an invalid port") from exc
    if port is not None and not 1 <= port <= 65535:
        raise ValueError("MQTT_BROKER has an invalid port")
    return parsed.hostname, port or (8883 if parsed.scheme == "ssl" else 1883)


def mqtt_config_from_env(environment=None) -> MQTTConfig:
    env = os.environ if environment is None else environment
    mode = str(env.get("APP_ENV", "development")).strip().lower()
    if mode not in {"development", "production"}:
        raise ValueError("APP_ENV must be development or production")

    broker = str(env.get("MQTT_BROKER", "")).strip()
    if not broker:
        if mode == "production":
            raise ValueError("MQTT_BROKER is required in production")
        broker = "tcp://localhost:1883"

    host, port = mqtt_host_port(broker)
    tls_enabled = urlparse(broker).scheme == "ssl"
    tls_setting = str(env.get("MQTT_TLS", "")).strip().lower()
    if tls_setting:
        if tls_setting not in {"true", "false"}:
            raise ValueError("MQTT_TLS must be true or false")
        if (tls_setting == "true") != tls_enabled:
            raise ValueError("MQTT_TLS must match the MQTT_BROKER scheme")

    username = str(env.get("MQTT_USERNAME", ""))
    password = str(env.get("MQTT_PASSWORD", ""))
    if bool(username) != bool(password):
        raise ValueError("MQTT_USERNAME and MQTT_PASSWORD must be configured together")
    if mode == "production":
        if not username or not password:
            raise ValueError("MQTT_USERNAME and MQTT_PASSWORD are required in production")
        if not tls_enabled:
            raise ValueError("MQTT_BROKER must use ssl:// in production")

    ca_cert = str(env.get("MQTT_CA_CERT", "")).strip() or None
    client_cert = str(env.get("MQTT_CLIENT_CERT", "")).strip() or None
    client_key = str(env.get("MQTT_CLIENT_KEY", "")).strip() or None
    if bool(client_cert) != bool(client_key):
        raise ValueError("MQTT_CLIENT_CERT and MQTT_CLIENT_KEY must be configured together")
    if not tls_enabled and (ca_cert or client_cert or client_key):
        raise ValueError("MQTT certificate settings require an ssl:// broker")
    if ca_cert and not Path(ca_cert).is_file():
        raise ValueError("MQTT_CA_CERT does not identify a readable certificate file")
    if client_cert:
        context = ssl.create_default_context(cafile=ca_cert)
        try:
            context.load_cert_chain(client_cert, client_key)
        except (OSError, ssl.SSLError) as exc:
            raise ValueError("MQTT client certificate or key is invalid") from exc

    return MQTTConfig(
        host=host,
        port=port,
        username=username,
        password=password,
        tls_enabled=tls_enabled,
        ca_cert=ca_cert,
        client_cert=client_cert,
        client_key=client_key,
    )


def configure_mqtt_client(client, config: MQTTConfig) -> None:
    if config.username:
        client.username_pw_set(config.username, config.password)
    if config.tls_enabled:
        client.tls_set(
            ca_certs=config.ca_cert,
            certfile=config.client_cert,
            keyfile=config.client_key,
            cert_reqs=ssl.CERT_REQUIRED,
            tls_version=ssl.PROTOCOL_TLS_CLIENT,
        )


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
    operating_load = max(
        0.0,
        min(1.0, state.operating_load + random.uniform(-0.1, 0.1)),
    )

    return ScooterState(
        scooter_id=state.scooter_id,
        battery_voltage=battery_voltage,
        battery_temp_c=battery_temp_c,
        motor_rpm=motor_rpm,
        odometer_km=odometer_km,
        operating_load=operating_load,
    )


def xmodel_measurements(
    state: ScooterState,
    lifecycle_progress: float,
) -> dict[str, float]:
    progress = max(0.0, min(1.0, lifecycle_progress))
    load = max(0.0, min(1.0, state.operating_load))
    power_consumption = 63.65 + (241.92 - 63.65) * load
    load_weight = 500 + (1499 - 500) * load
    torque = 77.19 + (334.98 - 77.19) * load

    return {
        "Motor_Temperature": min(82.30, 40 + 35 * progress + 8 * load),
        "Battery_Temperature": min(48.99, 30 + 15 * progress + 4 * load),
        "Motor_Vibration": min(1.7999, 0.10 + 1.5 * progress + 0.25 * load),
        "SoH": max(0.70, 1.0 - 0.30 * progress),
        "Power_Consumption": power_consumption,
        "Load_Weight": load_weight,
        "Motor_Torque": torque,
        "Brake_Pad_Wear": max(0.55, 0.95 - 0.40 * progress),
    }


def payload(
    state: ScooterState,
    clock: Optional[SimulationClock] = None,
) -> dict[str, object]:
    if clock is None:
        clock = SimulationClock(datetime.now(timezone.utc))

    return {
        "scooter_id": state.scooter_id,
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "battery_temp_c": round(state.battery_temp_c, 2),
        "battery_voltage": round(state.battery_voltage, 2),
        "motor_rpm": round(state.motor_rpm, 2),
        "odometer_km": round(state.odometer_km, 3),
        **{
            name: round(value, 3)
            for name, value in xmodel_measurements(
                state,
                clock.lifecycle_progress,
            ).items()
        },
        "model_timestamp": clock.model_timestamp.isoformat(),
        "data_source": "simulated",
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

    try:
        mqtt_config = mqtt_config_from_env()
    except ValueError as exc:
        parser.error(str(exc))
    topic_prefix = os.getenv("MQTT_PUBLISH_TOPIC_PREFIX", "evpulse/telemetry")

    client = mqtt.Client(mqtt.CallbackAPIVersion.VERSION2, client_id=f"evpulse-simulator-{random.randint(1000, 9999)}")
    configure_mqtt_client(client, mqtt_config)
    client.connect(mqtt_config.host, mqtt_config.port, keepalive=30)
    client.loop_start()
    saved_state = load_scooter_state()
    clock = saved_state.clock
    states = [
        ScooterState(
            scooter_id=f"SC-{idx + 1:03}",
            battery_voltage=random.uniform(51.5, 54.2),
            battery_temp_c=random.uniform(29, 37),
            motor_rpm=random.uniform(650, 1250),
            odometer_km=saved_state.odometers.get(f"SC-{idx + 1:03}", 0.0),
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

                message = payload(states[index], clock)
                topic = f"{topic_prefix}/{state.scooter_id}"

                client.publish(topic, json.dumps(message), qos=1)
                print(f"{topic} {message}", flush=True)

            clock.advance_cycle()
            tick += 1

        # Periodically persist cumulative odometer values.
            now = time.monotonic()

            if now - last_save >= STATE_SAVE_INTERVAL:
                save_scooter_state(states, clock)
                last_save = now

        # Maintain the configured simulation interval.
            time.sleep(args.interval)

    finally:
        try:
            save_scooter_state(states, clock)
            print("Scooter state persisted successfully.", flush=True)
        finally:
            client.loop_stop()
            client.disconnect()


if __name__ == "__main__":
    main()
