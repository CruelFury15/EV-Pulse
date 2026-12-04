import json
import math
import ssl
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import Mock, patch


sys.path.insert(0, str(Path(__file__).resolve().parent))
import main


class SimulatorTelemetryTests(unittest.TestCase):
    def setUp(self):
        self.temp_dir = tempfile.TemporaryDirectory()
        self.state_file = Path(self.temp_dir.name) / "scooter_state.json"
        self.state_file_patch = patch.object(main, "STATE_FILE", self.state_file)
        self.state_file_patch.start()
        self.addCleanup(self.state_file_patch.stop)
        self.addCleanup(self.temp_dir.cleanup)

    def test_local_mqtt_defaults_use_loopback_without_credentials(self):
        config = main.mqtt_config_from_env({"APP_ENV": "development"})

        self.assertEqual(config.host, "localhost")
        self.assertEqual(config.port, 1883)
        self.assertFalse(config.tls_enabled)
        self.assertEqual(config.username, "")
        self.assertEqual(config.password, "")

    def test_production_mqtt_requires_credentials_and_verified_tls(self):
        environment = {
            "APP_ENV": "production",
            "MQTT_BROKER": "ssl://broker.example:8883",
            "MQTT_TLS": "true",
        }
        with self.assertRaisesRegex(ValueError, "required in production"):
            main.mqtt_config_from_env(environment)

        environment.update({
            "MQTT_USERNAME": "simulator",
            "MQTT_PASSWORD": "configured-out-of-band",
        })
        config = main.mqtt_config_from_env(environment)

        self.assertTrue(config.tls_enabled)
        client = Mock()
        main.configure_mqtt_client(client, config)
        client.username_pw_set.assert_called_once_with(
            "simulator",
            "configured-out-of-band",
        )
        tls_options = client.tls_set.call_args.kwargs
        self.assertEqual(tls_options["cert_reqs"], ssl.CERT_REQUIRED)
        self.assertEqual(tls_options["tls_version"], ssl.PROTOCOL_TLS_CLIENT)

    def test_mqtt_rejects_mismatched_tls_and_credentials_in_url(self):
        with self.assertRaisesRegex(ValueError, "must match"):
            main.mqtt_config_from_env({
                "APP_ENV": "development",
                "MQTT_BROKER": "ssl://localhost:8883",
                "MQTT_TLS": "false",
            })

        with self.assertRaisesRegex(ValueError, "without credentials"):
            main.mqtt_config_from_env({
                "APP_ENV": "development",
                "MQTT_BROKER": "tcp://user:password@localhost:1883",
            })
        with self.assertRaisesRegex(ValueError, "invalid port"):
            main.mqtt_config_from_env({
                "APP_ENV": "development",
                "MQTT_BROKER": "tcp://localhost:70000",
            })

    def test_loads_legacy_odometer_only_state(self):
        self.state_file.write_text(
            json.dumps({"SC-001": {"odometer_km": 123.456}}),
            encoding="utf-8",
        )

        loaded = main.load_scooter_state()

        self.assertEqual(loaded.odometers, {"SC-001": 123.456})
        self.assertEqual(loaded.clock.lifecycle_cycles, 0)
        self.assertIsNotNone(loaded.clock.model_timestamp.tzinfo)

    def test_persists_and_restores_odometer_and_lifecycle_state(self):
        timestamp = datetime(2026, 1, 2, 3, 4, tzinfo=timezone.utc)
        state = main.ScooterState("SC-001", 52.4, 33.0, 1800, 123.4567)
        clock = main.SimulationClock(timestamp, 150)

        main.save_scooter_state([state], clock)
        loaded = main.load_scooter_state()

        self.assertEqual(loaded.odometers, {"SC-001": 123.457})
        self.assertEqual(loaded.clock.model_timestamp, timestamp)
        self.assertEqual(loaded.clock.lifecycle_cycles, 150)
        measurements = main.xmodel_measurements(
            state,
            loaded.clock.lifecycle_progress,
        )
        self.assertAlmostEqual(measurements["SoH"], 0.85)
        self.assertAlmostEqual(measurements["Brake_Pad_Wear"], 0.75)

    def test_model_measurements_are_finite_and_within_bounds(self):
        bounds = {
            "Motor_Temperature": (40, 82.30),
            "Battery_Temperature": (30, 48.99),
            "Motor_Vibration": (0.1, 1.7999),
            "SoH": (0.7, 1.0),
            "Power_Consumption": (63.65, 241.92),
            "Load_Weight": (500, 1499),
            "Motor_Torque": (77.19, 334.98),
            "Brake_Pad_Wear": (0.55, 0.95),
        }

        for progress in (0.0, 0.5, 1.0):
            for operating_load in (0.0, 1.0):
                with self.subTest(progress=progress, operating_load=operating_load):
                    state = main.ScooterState(
                        "SC-001",
                        52.4,
                        33.0,
                        4500,
                        operating_load=operating_load,
                    )
                    values = main.xmodel_measurements(state, progress)
                    self.assertEqual(set(values), set(bounds))
                    for name, value in values.items():
                        self.assertTrue(math.isfinite(value), name)
                        self.assertGreaterEqual(value, bounds[name][0], name)
                        self.assertLessEqual(value, bounds[name][1], name)

    def test_degradation_measurements_respect_maximum_dataset_bounds(self):
        state = main.ScooterState(
            "SC-001",
            52.4,
            33.0,
            1800,
            operating_load=1.0,
        )

        values = main.xmodel_measurements(state, 1.0)

        self.assertEqual(values["Motor_Temperature"], 82.30)
        self.assertEqual(values["Battery_Temperature"], 48.99)
        self.assertEqual(values["Motor_Vibration"], 1.7999)

    def test_operating_measurements_increase_with_operating_load(self):
        low_load = main.ScooterState(
            "SC-001", 52.4, 33.0, 4500, operating_load=0.0
        )
        high_load = main.ScooterState(
            "SC-001", 52.4, 33.0, 0, operating_load=1.0
        )

        low = main.xmodel_measurements(low_load, 0.25)
        high = main.xmodel_measurements(high_load, 0.25)

        for field in (
            "Load_Weight",
            "Motor_Torque",
            "Power_Consumption",
        ):
            with self.subTest(field=field):
                self.assertGreater(high[field], low[field])
        self.assertEqual(high["SoH"], low["SoH"])
        self.assertEqual(high["Brake_Pad_Wear"], low["Brake_Pad_Wear"])

        same_load_fast = main.ScooterState(
            "SC-001", 52.4, 33.0, 4500, operating_load=0.4
        )
        same_load_slow = main.ScooterState(
            "SC-001", 52.4, 33.0, 0, operating_load=0.4
        )
        fast_values = main.xmodel_measurements(same_load_fast, 0.0)
        slow_values = main.xmodel_measurements(same_load_slow, 1.0)
        for field in ("Power_Consumption", "Load_Weight", "Motor_Torque"):
            self.assertEqual(fast_values[field], slow_values[field])

    def test_next_state_updates_operating_load_independently_of_rpm(self):
        state_low_rpm = main.ScooterState(
            "SC-001", 52.4, 33.0, 500, operating_load=0.5
        )
        state_high_rpm = main.ScooterState(
            "SC-002", 52.4, 33.0, 3500, operating_load=0.5
        )
        controlled_random_values = [0.0, 1.0, 0.001, 0.1]

        with patch.object(main.random, "uniform", side_effect=controlled_random_values):
            low_rpm_next = main.next_state(state_low_rpm, 0, 1.0)
        with patch.object(main.random, "uniform", side_effect=controlled_random_values):
            high_rpm_next = main.next_state(state_high_rpm, 0, 1.0)

        self.assertNotEqual(low_rpm_next.motor_rpm, high_rpm_next.motor_rpm)
        self.assertEqual(low_rpm_next.operating_load, 0.6)
        self.assertEqual(low_rpm_next.operating_load, high_rpm_next.operating_load)

    def test_lifecycle_progression_advances_once_per_cycle(self):
        initial_time = datetime(2026, 1, 2, 3, 4, tzinfo=timezone.utc)
        clock = main.SimulationClock(initial_time)
        state = main.ScooterState("SC-001", 52.4, 33.0, 1800)
        initial = main.xmodel_measurements(state, clock.lifecycle_progress)

        clock.advance_cycle()
        clock.advance_cycle()
        advanced = main.xmodel_measurements(state, clock.lifecycle_progress)

        self.assertEqual(clock.lifecycle_cycles, 2)
        self.assertEqual(
            clock.model_timestamp - initial_time,
            timedelta(minutes=30),
        )
        self.assertLess(advanced["SoH"], initial["SoH"])
        self.assertLess(advanced["Brake_Pad_Wear"], initial["Brake_Pad_Wear"])
        self.assertGreater(advanced["Motor_Temperature"], initial["Motor_Temperature"])

        self.assertEqual(main.LIFECYCLE_CYCLES, 300)
        clock.lifecycle_cycles = main.LIFECYCLE_CYCLES
        self.assertEqual(clock.lifecycle_progress, 1.0)
        self.assertEqual(
            main.MODEL_CYCLE_DURATION * main.LIFECYCLE_CYCLES,
            timedelta(hours=75),
        )

    def test_degradation_targets_are_preserved(self):
        state = main.ScooterState(
            "SC-001", 52.4, 33.0, 1800, operating_load=0.0
        )

        early = main.xmodel_measurements(state, 0.0)
        late = main.xmodel_measurements(state, 1.0)

        self.assertEqual(
            (
                early["Motor_Temperature"],
                early["Battery_Temperature"],
                early["Motor_Vibration"],
                early["SoH"],
                early["Brake_Pad_Wear"],
            ),
            (40.0, 30.0, 0.1, 1.0, 0.95),
        )
        self.assertEqual(
            (
                late["Motor_Temperature"],
                late["Battery_Temperature"],
                late["Motor_Vibration"],
                late["SoH"],
                late["Brake_Pad_Wear"],
            ),
            (75.0, 45.0, 1.6, 0.7, 0.55),
        )

    def test_actual_timestamp_and_virtual_model_timestamp_are_separate(self):
        virtual_time = datetime(2020, 1, 1, tzinfo=timezone.utc)
        message = main.payload(
            main.ScooterState("SC-001", 52.4, 33.0, 1800),
            main.SimulationClock(virtual_time, 100),
        )

        actual_time = datetime.fromisoformat(message["timestamp"])
        self.assertEqual(message["model_timestamp"], virtual_time.isoformat())
        self.assertNotEqual(message["timestamp"], message["model_timestamp"])
        self.assertEqual(actual_time.utcoffset(), timezone.utc.utcoffset(actual_time))

    def test_existing_payload_fields_and_values_are_preserved(self):
        state = main.ScooterState("SC-001", 52.4, 33.0, 1800, 123.4567)
        message = main.payload(
            state,
            main.SimulationClock(
                datetime(2026, 1, 2, 3, 4, tzinfo=timezone.utc),
            ),
        )

        self.assertTrue(
            {
                "scooter_id",
                "timestamp",
                "battery_temp_c",
                "battery_voltage",
                "motor_rpm",
                "odometer_km",
            }.issubset(message)
        )
        self.assertEqual(message["scooter_id"], "SC-001")
        self.assertEqual(message["battery_temp_c"], 33.0)
        self.assertEqual(message["battery_voltage"], 52.4)
        self.assertEqual(message["motor_rpm"], 1800)
        self.assertEqual(message["odometer_km"], 123.457)
        self.assertEqual(message["data_source"], "simulated")
        self.assertTrue(
            {
                "Motor_Temperature",
                "Battery_Temperature",
                "Motor_Vibration",
                "SoH",
                "Power_Consumption",
                "Load_Weight",
                "Motor_Torque",
                "Brake_Pad_Wear",
            }.issubset(message)
        )


if __name__ == "__main__":
    unittest.main()
