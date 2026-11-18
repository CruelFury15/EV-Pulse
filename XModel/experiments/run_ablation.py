"""Controlled XModel RUL feature-ablation experiment.

Runs three XGBoost regression experiments on identical vehicle-level splits:
  A: elapsed-time only
  B: telemetry-only (raw + engineered historical telemetry features)
  C: elapsed-time + telemetry

This script imports the existing XModel feature-engineering implementation but
never writes to XModel/production. Results are written to a unique run folder
under XModel/experiments/results/.
"""

from __future__ import annotations

import hashlib
import json
import platform
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

import joblib
import numpy as np
import pandas as pd
import sklearn
import xgboost as xgb
from sklearn.metrics import mean_absolute_error, mean_squared_error, r2_score
from sklearn.model_selection import GroupShuffleSplit


# Resolve project paths and import the canonical feature engineering.
SCRIPT_PATH = Path(__file__).resolve()
XMODEL_DIR = SCRIPT_PATH.parents[1]
REPO_ROOT = XMODEL_DIR.parent
sys.path.insert(0, str(XMODEL_DIR))

import ev_rul_pipeline as pipeline  # noqa: E402  (intentional project import)


RANDOM_STATE_TEST = 42
RANDOM_STATE_VALIDATION = 43
TEST_GROUP_FRACTION = 0.20
VALIDATION_FRACTION_OF_REMAINDER = 0.20  # 16% of all vehicles overall
EXPECTED_INTERVAL = pd.Timedelta(minutes=15)
RUL_BINS = [0.0, 12.0, 24.0, 48.0, 75.0, np.inf]
RUL_BIN_LABELS = ["0-12h", "12-24h", "24-48h", "48-75h", "75h+"]


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def validate_sampling_and_schema(raw: pd.DataFrame) -> dict[str, Any]:
    required = {
        "Timestamp", "Vehicle_ID", "Motor_Temperature",
        "Battery_Temperature", "Motor_Vibration", "SoH",
        "Power_Consumption", "Load_Weight", "Motor_Torque",
        "Brake_Pad_Wear", "RUL_hours",
    }
    missing = sorted(required - set(raw.columns))
    if missing:
        raise ValueError(f"Dataset is missing required columns: {missing}")

    if raw["Vehicle_ID"].isna().any():
        raise ValueError("Vehicle_ID contains missing values.")
    if raw["Timestamp"].isna().any():
        raise ValueError("Timestamp contains invalid or missing values.")
    if raw["RUL_hours"].isna().any():
        raise ValueError("RUL_hours contains missing values.")
    if (raw["RUL_hours"] < 0).any():
        raise ValueError("RUL_hours contains negative target values.")

    duplicated = raw.duplicated(["Vehicle_ID", "Timestamp"]).sum()
    if duplicated:
        raise ValueError(
            f"Found {duplicated} duplicate Vehicle_ID/Timestamp records. "
            "Resolve duplicates before using row-based rolling windows."
        )

    ordered = raw.sort_values(["Vehicle_ID", "Timestamp"])
    intervals = ordered.groupby("Vehicle_ID", sort=False)["Timestamp"].diff().dropna()
    bad_intervals = intervals.ne(EXPECTED_INTERVAL)
    if bad_intervals.any():
        examples = intervals[bad_intervals].astype(str).value_counts().head(5).to_dict()
        raise ValueError(
            f"Found {int(bad_intervals.sum())} sampling intervals that are not "
            f"15 minutes. Examples: {examples}. The existing feature engineering "
            "uses row counts as 15-minute windows, so irregular sampling must "
            "be handled explicitly rather than silently accepted."
        )

    return {
        "rows": int(len(raw)),
        "vehicles": int(raw["Vehicle_ID"].nunique()),
        "sampling_intervals_checked": int(len(intervals)),
        "non_15_minute_intervals": int(bad_intervals.sum()),
        "timestamp_min": raw["Timestamp"].min().isoformat(),
        "timestamp_max": raw["Timestamp"].max().isoformat(),
        "rul_min_hours": float(raw["RUL_hours"].min()),
        "rul_max_hours": float(raw["RUL_hours"].max()),
    }


def make_vehicle_splits(df: pd.DataFrame) -> tuple[pd.DataFrame, pd.DataFrame, pd.DataFrame]:
    groups = df["Vehicle_ID"]

    outer = GroupShuffleSplit(
        n_splits=1,
        test_size=TEST_GROUP_FRACTION,
        random_state=RANDOM_STATE_TEST,
    )
    train_validation_pos, test_pos = next(outer.split(df, groups=groups))

    train_validation = df.iloc[train_validation_pos].copy()
    test_df = df.iloc[test_pos].copy()

    inner = GroupShuffleSplit(
        n_splits=1,
        test_size=VALIDATION_FRACTION_OF_REMAINDER,
        random_state=RANDOM_STATE_VALIDATION,
    )
    train_pos, validation_pos = next(
        inner.split(train_validation, groups=train_validation["Vehicle_ID"])
    )
    train_df = train_validation.iloc[train_pos].copy()
    validation_df = train_validation.iloc[validation_pos].copy()

    train_vehicles = set(train_df["Vehicle_ID"].unique())
    validation_vehicles = set(validation_df["Vehicle_ID"].unique())
    test_vehicles = set(test_df["Vehicle_ID"].unique())

    if train_vehicles & validation_vehicles:
        raise AssertionError("Vehicle overlap between train and validation sets.")
    if train_vehicles & test_vehicles:
        raise AssertionError("Vehicle overlap between train and test sets.")
    if validation_vehicles & test_vehicles:
        raise AssertionError("Vehicle overlap between validation and test sets.")

    return train_df, validation_df, test_df


def metric_summary(actual: np.ndarray, predicted: np.ndarray) -> dict[str, float]:
    return {
        "rmse_hours": float(np.sqrt(mean_squared_error(actual, predicted))),
        "mae_hours": float(mean_absolute_error(actual, predicted)),
        "r2": float(r2_score(actual, predicted)),
    }


def evaluate_predictions(
    model_name: str,
    test_df: pd.DataFrame,
    predicted_raw: np.ndarray,
) -> tuple[dict[str, Any], pd.DataFrame, pd.DataFrame, pd.DataFrame]:
    actual = test_df["RUL_hours"].to_numpy(dtype=float)
    predicted = np.maximum(predicted_raw.astype(float), 0.0)
    vehicle_ids = test_df["Vehicle_ID"].astype(str).to_numpy()

    overall = metric_summary(actual, predicted)
    overall["negative_raw_prediction_fraction"] = float(np.mean(predicted_raw < 0))

    prediction_df = pd.DataFrame({
        "model": model_name,
        "Vehicle_ID": vehicle_ids,
        "Timestamp": test_df["Timestamp"].to_numpy(),
        "actual_RUL_hours": actual,
        "predicted_RUL_hours": predicted,
        "raw_predicted_RUL_hours": predicted_raw.astype(float),
        "absolute_error_hours": np.abs(actual - predicted),
    })

    per_vehicle_rows: list[dict[str, Any]] = []
    for vehicle_id, group in prediction_df.groupby("Vehicle_ID", sort=True):
        per_vehicle_rows.append({
            "model": model_name,
            "Vehicle_ID": vehicle_id,
            "rows": int(len(group)),
            "mae_hours": float(mean_absolute_error(
                group["actual_RUL_hours"], group["predicted_RUL_hours"]
            )),
            "rmse_hours": float(np.sqrt(mean_squared_error(
                group["actual_RUL_hours"], group["predicted_RUL_hours"]
            ))),
        })
    per_vehicle_df = pd.DataFrame(per_vehicle_rows)
    overall["macro_vehicle_mae_hours"] = float(per_vehicle_df["mae_hours"].mean())
    overall["macro_vehicle_rmse_hours"] = float(per_vehicle_df["rmse_hours"].mean())

    prediction_df["rul_band"] = pd.cut(
        prediction_df["actual_RUL_hours"],
        bins=RUL_BINS,
        labels=RUL_BIN_LABELS,
        right=False,
        include_lowest=True,
    )
    band_rows: list[dict[str, Any]] = []
    for band in RUL_BIN_LABELS:
        subset = prediction_df[prediction_df["rul_band"] == band]
        if subset.empty:
            band_rows.append({
                "model": model_name,
                "rul_band": band,
                "rows": 0,
                "mae_hours": None,
                "rmse_hours": None,
            })
        else:
            band_rows.append({
                "model": model_name,
                "rul_band": band,
                "rows": int(len(subset)),
                "mae_hours": float(mean_absolute_error(
                    subset["actual_RUL_hours"], subset["predicted_RUL_hours"]
                )),
                "rmse_hours": float(np.sqrt(mean_squared_error(
                    subset["actual_RUL_hours"], subset["predicted_RUL_hours"]
                ))),
            })
    band_df = pd.DataFrame(band_rows)
    prediction_df.drop(columns=["rul_band"], inplace=True)
    return overall, prediction_df, per_vehicle_df, band_df


def train_one_model(
    model_name: str,
    feature_columns: list[str],
    train_df: pd.DataFrame,
    validation_df: pd.DataFrame,
    test_df: pd.DataFrame,
    run_dir: Path,
) -> tuple[dict[str, Any], pd.DataFrame, pd.DataFrame, pd.DataFrame]:
    if not feature_columns:
        raise ValueError(f"{model_name} has no input features.")

    # Confirm every model uses the exact same vehicle partitions and target rows.
    x_train = train_df[feature_columns]
    x_validation = validation_df[feature_columns]
    x_test = test_df[feature_columns]
    y_train = train_df["RUL_hours"].astype(float)
    y_validation = validation_df["RUL_hours"].astype(float)
    y_test = test_df["RUL_hours"].astype(float)

    for split_name, matrix in (
        ("train", x_train), ("validation", x_validation), ("test", x_test)
    ):
        if not all(pd.api.types.is_numeric_dtype(dtype) for dtype in matrix.dtypes):
            raise TypeError(f"{model_name}: non-numeric feature found in {split_name}.")
        values = matrix.to_numpy(dtype=np.float64)
        if not np.isfinite(values).all():
            raise ValueError(f"{model_name}: non-finite feature found in {split_name}.")

    # Stage 1: select boosting rounds on validation only. The test set is not
    # passed to fit(), eval_set, early stopping, or any model-selection step.
    selector_params = dict(pipeline.REG_PARAMS)
    selector = xgb.XGBRegressor(**selector_params, verbosity=0)
    selector.fit(
        x_train,
        y_train,
        eval_set=[(x_validation, y_validation)],
        verbose=False,
    )
    best_iteration = int(getattr(selector, "best_iteration", selector_params["n_estimators"] - 1))
    selected_rounds = max(1, best_iteration + 1)

    # Stage 2: refit on train + validation using the selected number of rounds.
    final_params = dict(pipeline.REG_PARAMS)
    final_params.pop("early_stopping_rounds", None)
    final_params["n_estimators"] = selected_rounds
    final_model = xgb.XGBRegressor(**final_params, verbosity=0)

    train_validation_df = pd.concat([train_df, validation_df], axis=0).sort_index()
    x_train_validation = train_validation_df[feature_columns]
    y_train_validation = train_validation_df["RUL_hours"].astype(float)
    final_model.fit(x_train_validation, y_train_validation, verbose=False)

    predicted_raw = final_model.predict(x_test)
    metrics, predictions_df, per_vehicle_df, bands_df = evaluate_predictions(
        model_name, test_df, predicted_raw
    )
    metrics["feature_count"] = int(len(feature_columns))
    metrics["best_iteration_zero_based"] = best_iteration
    metrics["selected_boosting_rounds"] = selected_rounds
    metrics["validation_rmse_at_best_iteration_hours"] = float(
        np.sqrt(mean_squared_error(y_validation, selector.predict(x_validation)))
    )

    # Store experimental models only under this unique run directory.
    joblib.dump(final_model, run_dir / f"{model_name.lower()}_regressor.joblib")
    print(
        f"{model_name}: features={len(feature_columns)}, rounds={selected_rounds}, "
        f"test MAE={metrics['mae_hours']:.4f}h, "
        f"test RMSE={metrics['rmse_hours']:.4f}h, R2={metrics['r2']:.5f}"
    )
    return metrics, predictions_df, per_vehicle_df, bands_df


def main() -> None:
    dataset_path = Path(pipeline.DATA_PATH).resolve()
    if not dataset_path.is_file():
        raise FileNotFoundError(f"Active XModel dataset not found: {dataset_path}")

    run_id = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    results_root = XMODEL_DIR / "experiments" / "results"
    results_root.mkdir(parents=True, exist_ok=True)
    # Keep generated models and reports out of Git by default. This narrow
    # ignore file applies only to experiment result artifacts.
    results_gitignore = results_root / ".gitignore"
    if not results_gitignore.exists():
        results_gitignore.write_text("*\n!.gitignore\n", encoding="utf-8")
    run_dir = results_root / f"ablation_{run_id}"
    run_dir.mkdir(parents=False, exist_ok=False)

    print("=" * 78)
    print("XMODEL RUL FEATURE ABLATION — EXPERIMENT ONLY")
    print("=" * 78)
    print(f"Dataset: {dataset_path}")

    dataset_hash = sha256_file(dataset_path)
    raw = pipeline.load_and_validate(str(dataset_path))
    sampling_summary = validate_sampling_and_schema(raw)
    df_fe = pipeline.engineer_features(raw)

    if "elapsed_hours" not in df_fe.columns:
        raise ValueError("Canonical feature engineering did not create elapsed_hours.")
    if df_fe.empty:
        raise ValueError("Feature engineering produced an empty dataset.")

    excluded = {"Timestamp", "Vehicle_ID", "RUL_hours"}
    all_feature_columns = [
        column for column in df_fe.columns if column not in excluded
    ]
    time_features = ["elapsed_hours"]
    telemetry_features = [
        column for column in all_feature_columns if column != "elapsed_hours"
    ]
    if not telemetry_features:
        raise ValueError("No telemetry features remain after excluding elapsed_hours.")

    # Identical rows and vehicle assignments are used for all three models.
    train_df, validation_df, test_df = make_vehicle_splits(df_fe)

    split_summary = {}
    for name, split_df in (
        ("train", train_df), ("validation", validation_df), ("test", test_df)
    ):
        split_summary[name] = {
            "rows": int(len(split_df)),
            "vehicles": int(split_df["Vehicle_ID"].nunique()),
            "critical_rows_rul_le_24h": int((split_df["RUL_hours"] <= 24.0).sum()),
        }

    print("\nVehicle-level split (same rows for all models):")
    for name, info in split_summary.items():
        print(f"  {name:10s}: {info['rows']:>7,} rows | {info['vehicles']:>4} vehicles")

    print("\nFeature groups:")
    print(f"  A — time-only       : {time_features}")
    print(f"  B — telemetry-only  : {len(telemetry_features)} features")
    print(f"  C — combined        : {len(all_feature_columns)} features")

    experiment_definitions = [
        ("A_TIME_ONLY", time_features),
        ("B_TELEMETRY_ONLY", telemetry_features),
        ("C_COMBINED", all_feature_columns),
    ]

    metric_rows: list[dict[str, Any]] = []
    prediction_frames: list[pd.DataFrame] = []
    vehicle_frames: list[pd.DataFrame] = []
    band_frames: list[pd.DataFrame] = []

    for model_name, feature_columns in experiment_definitions:
        metrics, predictions, per_vehicle, bands = train_one_model(
            model_name,
            feature_columns,
            train_df,
            validation_df,
            test_df,
            run_dir,
        )
        metric_rows.append({"model": model_name, **metrics})
        prediction_frames.append(predictions)
        vehicle_frames.append(per_vehicle)
        band_frames.append(bands)

    metrics_df = pd.DataFrame(metric_rows)
    predictions_df = pd.concat(prediction_frames, ignore_index=True)
    vehicle_metrics_df = pd.concat(vehicle_frames, ignore_index=True)
    band_metrics_df = pd.concat(band_frames, ignore_index=True)

    metrics_df.to_csv(run_dir / "model_metrics.csv", index=False)
    predictions_df.to_csv(run_dir / "test_predictions.csv", index=False)
    vehicle_metrics_df.to_csv(run_dir / "per_vehicle_metrics.csv", index=False)
    band_metrics_df.to_csv(run_dir / "rul_band_metrics.csv", index=False)

    metadata = {
        "experiment": "XModel RUL feature ablation",
        "run_id_utc": run_id,
        "dataset_path": str(dataset_path),
        "dataset_sha256": dataset_hash,
        "dataset_summary": sampling_summary,
        "feature_engineering_source": str((XMODEL_DIR / "ev_rul_pipeline.py").resolve()),
        "feature_engineering_reused": True,
        "feature_groups": {
            "A_TIME_ONLY": time_features,
            "B_TELEMETRY_ONLY": telemetry_features,
            "C_COMBINED": all_feature_columns,
        },
        "split": {
            "method": "two-stage GroupShuffleSplit by Vehicle_ID",
            "test_random_state": RANDOM_STATE_TEST,
            "validation_random_state": RANDOM_STATE_VALIDATION,
            "test_fraction_of_vehicles": TEST_GROUP_FRACTION,
            "validation_fraction_of_remaining_vehicles": VALIDATION_FRACTION_OF_REMAINDER,
            "summary": split_summary,
            "vehicle_overlap": False,
        },
        "training": {
            "model": "XGBRegressor",
            "parameters_from_existing_pipeline": dict(pipeline.REG_PARAMS),
            "scaling": "not used; XGBoost tree model",
            "early_stopping": "validation set only",
            "final_fit": "refit on train + validation using selected boosting rounds",
            "test_used_for_model_selection": False,
            "classification_and_threshold_tuning": "excluded from this regression ablation",
        },
        "runtime_versions": {
            "python": platform.python_version(),
            "pandas": pd.__version__,
            "numpy": np.__version__,
            "scikit_learn": sklearn.__version__,
            "xgboost": xgb.__version__,
        },
        "interpretation_caveat": (
            "This experiment measures predictive information in this dataset. "
            "It does not prove real-world validity if telemetry was synthetically "
            "generated from RUL or otherwise contains target-derived patterns."
        ),
    }
    (run_dir / "experiment_metadata.json").write_text(
        json.dumps(metadata, indent=2, default=str), encoding="utf-8"
    )

    print("\n" + "=" * 78)
    print("ABLATION RESULTS — HELD-OUT VEHICLES")
    print("=" * 78)
    display_columns = [
        "model", "feature_count", "selected_boosting_rounds",
        "rmse_hours", "mae_hours", "r2",
        "macro_vehicle_mae_hours", "macro_vehicle_rmse_hours",
    ]
    print(metrics_df[display_columns].to_string(index=False, float_format=lambda v: f"{v:.4f}"))
    print(f"\nResults saved to: {run_dir}")
    print("Production model artifacts were not modified.")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(f"\nEXPERIMENT FAILED: {type(exc).__name__}: {exc}", file=sys.stderr)
        raise
