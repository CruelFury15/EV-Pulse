import importlib.util
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch


REPO_DIR = Path(__file__).resolve().parents[2]


def load_api_module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    if spec is None or spec.loader is None:
        raise ImportError(f"Unable to load API module from {path}")

    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


API_MODULES = {
    "ai_service": load_api_module(
        "ai_service_api",
        REPO_DIR / "ev-pulse-telementry" / "ai-service" / "main.py",
    ),
    "xmodel": load_api_module(
        "xmodel_api",
        REPO_DIR / "XModel" / "app.py",
    ),
}


def valid_readings(count):
    start = datetime(2026, 1, 1, tzinfo=timezone.utc)
    sensors = {
        "Motor_Temperature": 40.0,
        "Battery_Temperature": 35.0,
        "Motor_Vibration": 0.2,
        "SoH": 0.9,
        "Power_Consumption": 100.0,
        "Load_Weight": 1000,
        "Motor_Torque": 150.0,
        "Brake_Pad_Wear": 0.8,
    }
    return [
        {
            "Timestamp": (start + timedelta(minutes=15 * index)).isoformat(),
            **sensors,
        }
        for index in range(count)
    ]


class MinimumHistoryTests(unittest.TestCase):
    def test_96_readings_are_rejected(self):
        readings = valid_readings(96)

        for name, module in API_MODULES.items():
            with self.subTest(api=name):
                response = module.app.test_client().post(
                    "/predict",
                    json={"vehicle_id": "test-scooter", "readings": readings},
                )
                self.assertEqual(response.status_code, 400)
                self.assertIn("97", response.get_json()["error"])

    def test_97_valid_readings_are_accepted(self):
        readings = valid_readings(97)

        for name, module in API_MODULES.items():
            with self.subTest(api=name):
                response = module.app.test_client().post(
                    "/predict",
                    json={"vehicle_id": "test-scooter", "readings": readings},
                )
                self.assertEqual(response.status_code, 200, response.get_json())
                self.assertIn("rul_predicted_hours", response.get_json())

    def test_missing_sensor_value_is_rejected(self):
        readings = valid_readings(97)
        del readings[50]["Motor_Vibration"]

        for name, module in API_MODULES.items():
            with self.subTest(api=name):
                response = module.app.test_client().post(
                    "/predict",
                    json={"vehicle_id": "test-scooter", "readings": readings},
                )
                self.assertEqual(response.status_code, 400)
                self.assertTrue(response.get_json()["error"])

    def test_xmodel_predict_single_pads_97_readings_and_preserves_response(self):
        xmodel = API_MODULES["xmodel"]
        reading = valid_readings(1)[0]
        reading["vehicle_id"] = "test-scooter"

        with patch.object(
            xmodel,
            "engineer_features",
            wraps=xmodel.engineer_features,
        ) as engineer_features:
            response = xmodel.app.test_client().post(
                "/predict/single",
                json=reading,
            )

        self.assertEqual(response.status_code, 200, response.get_json())
        body = response.get_json()
        self.assertEqual(
            set(body),
            {
                "vehicle_id",
                "rul_predicted_hours",
                "rul_conservative_hours",
                "failure_probability",
                "is_critical",
                "maintenance_alert",
                "alert_message",
                "note",
            },
        )
        self.assertEqual(body["vehicle_id"], "test-scooter")
        self.assertEqual(
            body["note"],
            "Single-reading mode — history padded with anchor values. Use /predict for accurate results.",
        )
        self.assertEqual(len(engineer_features.call_args.args[0]), 97)


if __name__ == "__main__":
    unittest.main()
