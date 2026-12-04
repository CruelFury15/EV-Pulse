import importlib.util
import json
import os
import sys
import unittest
from pathlib import Path
from unittest.mock import mock_open, patch


APP_PATH = Path(__file__).with_name("app.py")
MODULE_NAME = "_xmodel_security_test_app"
TOKEN = "local-test-xmodel-service-token"
METADATA = {
    "feature_columns": [],
    "critical_threshold_h": 24.0,
    "safety_margin_h": 2.0,
    "optimal_cls_threshold": 0.6,
}


def load_app(environment):
    sys.modules.pop(MODULE_NAME, None)
    spec = importlib.util.spec_from_file_location(MODULE_NAME, APP_PATH)
    module = importlib.util.module_from_spec(spec)
    with (
        patch("builtins.open", mock_open(read_data=json.dumps(METADATA))),
        patch("joblib.load", return_value=object()),
        patch("dotenv.load_dotenv"),
        patch.dict(os.environ, environment, clear=False),
    ):
        spec.loader.exec_module(module)
    return module


class XModelSecurityTests(unittest.TestCase):
    def setUp(self):
        self.module = load_app({
            "APP_ENV": "development",
            "XMODEL_API_HOST": "127.0.0.1",
            "XMODEL_API_PORT": "5001",
            "XMODEL_DEBUG": "false",
            "XMODEL_API_TOKEN": TOKEN,
        })
        self.module.app.config.update(
            TESTING=True,
            XMODEL_API_TOKEN=TOKEN,
            XMODEL_AUTH_REQUIRED=True,
        )
        self.client = self.module.app.test_client()

    def test_prediction_routes_reject_missing_and_invalid_bearer_tokens(self):
        for endpoint in ("/predict", "/predict/single"):
            for headers in ({}, {"Authorization": "Bearer invalid"}):
                with self.subTest(endpoint=endpoint, headers=bool(headers)):
                    response = self.client.post(endpoint, json={}, headers=headers)
                    self.assertEqual(response.status_code, 401)
                    self.assertEqual(response.get_json(), {"error": "unauthorized"})
                    self.assertNotIn(TOKEN, response.get_data(as_text=True))

    def test_authorized_prediction_reaches_request_validation_and_health_is_public(self):
        headers = {"Authorization": f"Bearer {TOKEN}"}
        response = self.client.post("/predict", json={}, headers=headers)
        self.assertEqual(response.status_code, 400)
        self.assertEqual(
            response.get_json()["error"],
            "'readings' key missing from request body",
        )
        health = self.client.get("/health")
        self.assertEqual(health.status_code, 200)
        self.assertEqual(health.get_json(), {"status": "ok"})

    def test_oversized_request_has_a_bounded_json_error(self):
        response = self.client.post(
            "/predict",
            data=b"x" * ((1 << 20) + 1),
            content_type="application/json",
            headers={"Authorization": f"Bearer {TOKEN}"},
        )
        self.assertEqual(response.status_code, 413)
        self.assertEqual(response.get_json(), {"error": "request body too large"})

    def test_prediction_routes_reject_out_of_range_and_non_finite_sensors(self):
        headers = {"Authorization": f"Bearer {TOKEN}"}
        reading = {
            "Timestamp": "2026-12-02T12:00:00Z",
            "Motor_Temperature": 55,
            "Battery_Temperature": 35,
            "Motor_Vibration": 0.5,
            "SoH": 0.9,
            "Power_Consumption": 120,
            "Load_Weight": 800,
            "Motor_Torque": 180,
            "Brake_Pad_Wear": 0.8,
        }
        single = {**reading, "Motor_Temperature": float("inf")}
        single_response = self.client.post(
            "/predict/single",
            json=single,
            headers=headers,
        )
        self.assertEqual(single_response.status_code, 400)

        invalid_batch_reading = {**reading, "Motor_Temperature": 100}
        batch_response = self.client.post(
            "/predict",
            json={"readings": [invalid_batch_reading] * 97},
            headers=headers,
        )
        self.assertEqual(batch_response.status_code, 400)
        self.assertIn("supported ranges", batch_response.get_json()["error"])

    def test_prediction_errors_do_not_expose_internal_details(self):
        reading = {
            "Timestamp": "2026-12-02T12:00:00Z",
            "Motor_Temperature": 55,
            "Battery_Temperature": 35,
            "Motor_Vibration": 0.5,
            "SoH": 0.9,
            "Power_Consumption": 120,
            "Load_Weight": 800,
            "Motor_Torque": 180,
            "Brake_Pad_Wear": 0.8,
        }
        with self.assertLogs(self.module.app.logger.name, level="ERROR") as captured:
            response = self.client.post(
                "/predict/single",
                json=reading,
                headers={"Authorization": f"Bearer {TOKEN}"},
            )
        body = response.get_data(as_text=True)
        logs = "\n".join(captured.output)
        self.assertEqual(response.status_code, 500)
        self.assertEqual(response.get_json(), {"error": "prediction failed"})
        self.assertNotIn(TOKEN, body)
        self.assertNotIn("transform", body)
        self.assertNotIn(TOKEN, logs)
        self.assertNotIn("transform", logs)

    def test_production_and_network_bind_require_a_service_token(self):
        for environment in (
            {
                "APP_ENV": "production",
                "XMODEL_API_HOST": "127.0.0.1",
                "XMODEL_API_TOKEN": "",
            },
            {
                "APP_ENV": "development",
                "XMODEL_API_HOST": "0.0.0.0",
                "XMODEL_API_TOKEN": "",
            },
        ):
            with self.subTest(environment=environment["APP_ENV"]):
                with self.assertRaisesRegex(RuntimeError, "XMODEL_API_TOKEN is required"):
                    load_app({
                        "XMODEL_API_PORT": "5001",
                        "XMODEL_DEBUG": "false",
                        **environment,
                    })

    def test_production_rejects_debug_mode_and_placeholder_tokens(self):
        base_environment = {
            "APP_ENV": "production",
            "XMODEL_API_HOST": "127.0.0.1",
            "XMODEL_API_PORT": "5001",
            "XMODEL_API_TOKEN": "a" * 40,
        }
        with self.assertRaisesRegex(RuntimeError, "XMODEL_DEBUG must be false"):
            load_app({**base_environment, "XMODEL_DEBUG": "true"})
        with self.assertRaisesRegex(RuntimeError, "must not be a placeholder"):
            load_app({
                **base_environment,
                "XMODEL_API_TOKEN": "your_" + "a" * 40,
                "XMODEL_DEBUG": "false",
            })


if __name__ == "__main__":
    unittest.main()
