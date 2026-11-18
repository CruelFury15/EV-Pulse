"""Validation-only convergence diagnostic for XModel telemetry ablations.

Trains only the telemetry-only and combined regression selectors. It reuses
XModel's canonical feature engineering and the exact split logic/seeds from
run_ablation.py, but deliberately does NOT access test targets, evaluate a test
set, save a deployable model, or touch XModel/production.

Outputs per-iteration train/validation RMSE curves and a compact summary in a
new timestamped results directory.
"""
from __future__ import annotations

import hashlib
import json
import os
import platform
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

import numpy as np
import pandas as pd
import xgboost as xgb

SCRIPT_PATH = Path(__file__).resolve()
EXPERIMENTS_DIR = SCRIPT_PATH.parent
sys.path.insert(0, str(EXPERIMENTS_DIR))

import run_ablation  # noqa: E402

MAX_ESTIMATORS = 5000
EARLY_STOPPING_PATIENCE = 100
MODELS = ("B_TELEMETRY_ONLY", "C_COMBINED")


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def main() -> None:
    dataset_path = Path(run_ablation.pipeline.DATA_PATH).resolve()
    if not dataset_path.is_file():
        raise FileNotFoundError(f"Dataset not found: {dataset_path}")

    run_id = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    results_root = run_ablation.XMODEL_DIR / "experiments" / "results"
    results_root.mkdir(parents=True, exist_ok=True)
    ignore_file = results_root / ".gitignore"
    if not ignore_file.exists():
        ignore_file.write_text("*\n!.gitignore\n", encoding="utf-8")
    run_dir = results_root / f"convergence_{run_id}"
    run_dir.mkdir(parents=False, exist_ok=False)

    print("=" * 78)
    print("XMODEL ABLATION — VALIDATION CONVERGENCE DIAGNOSTIC")
    print("=" * 78)
    print(f"Dataset: {dataset_path}")
    print(f"SHA256: {sha256_file(dataset_path)}")
    print(f"Maximum estimators: {MAX_ESTIMATORS}")
    print(f"Early-stopping patience: {EARLY_STOPPING_PATIENCE}")
    print("Test data: NOT evaluated or used for model selection")
    print("Production artifacts: untouched")

    raw = run_ablation.pipeline.load_and_validate(str(dataset_path))
    sampling_summary = run_ablation.validate_sampling_and_schema(raw)
    df_fe = run_ablation.pipeline.engineer_features(raw)

    excluded = {"Timestamp", "Vehicle_ID", "RUL_hours"}
    all_features = [column for column in df_fe.columns if column not in excluded]
    telemetry_features = [c for c in all_features if c != "elapsed_hours"]

    # Preserve the original ablation's deterministic vehicle partitions.
    train_df, validation_df, _unused_test_df = run_ablation.make_vehicle_splits(df_fe)
    del _unused_test_df  # Never use test rows or labels in this diagnostic.

    print("\nVehicle partitions (test partition is intentionally unused):")
    print(f"  Train      : {len(train_df):,} rows | {train_df['Vehicle_ID'].nunique()} vehicles")
    print(f"  Validation : {len(validation_df):,} rows | {validation_df['Vehicle_ID'].nunique()} vehicles")

    feature_groups = {
        "B_TELEMETRY_ONLY": telemetry_features,
        "C_COMBINED": all_features,
    }

    curve_frames: list[pd.DataFrame] = []
    summary: dict[str, Any] = {}

    for model_name in MODELS:
        features = feature_groups[model_name]
        x_train = train_df[features]
        x_validation = validation_df[features]
        y_train = train_df["RUL_hours"].astype(float)
        y_validation = validation_df["RUL_hours"].astype(float)

        for split_name, matrix in (("train", x_train), ("validation", x_validation)):
            values = matrix.to_numpy(dtype=np.float64)
            if not np.isfinite(values).all():
                raise ValueError(f"{model_name}: non-finite values in {split_name} features")

        params = dict(run_ablation.pipeline.REG_PARAMS)
        params["n_estimators"] = MAX_ESTIMATORS
        params["early_stopping_rounds"] = EARLY_STOPPING_PATIENCE

        selector = xgb.XGBRegressor(**params, verbosity=0)
        selector.fit(
            x_train,
            y_train,
            eval_set=[(x_train, y_train), (x_validation, y_validation)],
            verbose=False,
        )

        history = selector.evals_result()
        train_curve = history.get("validation_0", {}).get("rmse")
        validation_curve = history.get("validation_1", {}).get("rmse")
        if not train_curve or not validation_curve:
            raise RuntimeError(
                f"Could not find train/validation RMSE history for {model_name}. "
                f"Available keys: {list(history)}"
            )

        curve = pd.DataFrame({
            "model": model_name,
            "iteration": np.arange(1, len(validation_curve) + 1),
            "train_rmse_hours": np.asarray(train_curve, dtype=float),
            "validation_rmse_hours": np.asarray(validation_curve, dtype=float),
        })
        curve_frames.append(curve)

        best_iteration = int(getattr(selector, "best_iteration", len(validation_curve) - 1))
        best_rounds = best_iteration + 1
        best_validation_rmse = float(validation_curve[best_iteration])
        last_validation_rmse = float(validation_curve[-1])
        last_train_rmse = float(train_curve[-1])
        reached_cap = len(validation_curve) >= MAX_ESTIMATORS

        summary[model_name] = {
            "feature_count": len(features),
            "best_iteration_zero_based": best_iteration,
            "selected_boosting_rounds": best_rounds,
            "best_validation_rmse_hours": best_validation_rmse,
            "last_validation_rmse_hours": last_validation_rmse,
            "last_train_rmse_hours": last_train_rmse,
            "iterations_completed": len(validation_curve),
            "reached_estimator_cap": reached_cap,
            "early_stopping_patience": EARLY_STOPPING_PATIENCE,
            "validation_rmse_at_checkpoints": {
                str(i): float(validation_curve[i - 1])
                for i in (1, 10, 25, 50, 100, 250, 500, 1000, 1500, 2000, 3000, 4000, 5000)
                if i <= len(validation_curve)
            },
        }

        print(
            f"\n{model_name}: features={len(features)}, "
            f"rounds={best_rounds}, best validation RMSE={best_validation_rmse:.6f}h, "
            f"last validation RMSE={last_validation_rmse:.6f}h, "
            f"cap_reached={reached_cap}"
        )

        del selector

    curves_df = pd.concat(curve_frames, ignore_index=True)
    curves_df.to_csv(run_dir / "validation_learning_curves.csv", index=False)

    metadata = {
        "experiment": "XModel validation-only boosting convergence diagnostic",
        "run_id_utc": run_id,
        "dataset_path": str(dataset_path),
        "dataset_sha256": sha256_file(dataset_path),
        "dataset_summary": sampling_summary,
        "split": {
            "method": "same two-stage GroupShuffleSplit as run_ablation.py",
            "test_random_state": run_ablation.RANDOM_STATE_TEST,
            "validation_random_state": run_ablation.RANDOM_STATE_VALIDATION,
            "test_fraction_of_vehicles": run_ablation.TEST_GROUP_FRACTION,
            "validation_fraction_of_remaining_vehicles": run_ablation.VALIDATION_FRACTION_OF_REMAINDER,
            "train_rows": len(train_df),
            "train_vehicles": int(train_df["Vehicle_ID"].nunique()),
            "validation_rows": len(validation_df),
            "validation_vehicles": int(validation_df["Vehicle_ID"].nunique()),
            "test_partition_used": False,
        },
        "training": {
            "model": "XGBRegressor",
            "max_estimators": MAX_ESTIMATORS,
            "early_stopping_patience": EARLY_STOPPING_PATIENCE,
            "base_parameters": dict(run_ablation.pipeline.REG_PARAMS),
            "eval_sets": ["training", "validation"],
            "early_stopping_monitors_last_eval_set": "validation",
            "saved_deployable_models": False,
            "test_evaluated": False,
        },
        "runtime_versions": {
            "python": platform.python_version(),
            "pandas": pd.__version__,
            "numpy": np.__version__,
            "xgboost": xgb.__version__,
        },
        "models": summary,
        "interpretation_caveat": (
            "This diagnostic assesses optimization convergence on the validation split. "
            "It does not validate physical causality or real-world model performance."
        ),
    }
    (run_dir / "convergence_summary.json").write_text(
        json.dumps(metadata, indent=2, default=str), encoding="utf-8"
    )

    print("\n" + "=" * 78)
    print("CONVERGENCE SUMMARY")
    print("=" * 78)
    for name, values in summary.items():
        status = "REACHED CAP — convergence not established" if values["reached_estimator_cap"] else "EARLY STOPPED — validation convergence observed"
        print(
            f"{name}: best_round={values['selected_boosting_rounds']}, "
            f"best_val_RMSE={values['best_validation_rmse_hours']:.6f}h — {status}"
        )
    print(f"\nLearning curves: {run_dir / 'validation_learning_curves.csv'}")
    print(f"Summary: {run_dir / 'convergence_summary.json'}")
    print("No test-set metrics were computed. Production artifacts were untouched.")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(f"\nCONVERGENCE DIAGNOSTIC FAILED: {type(exc).__name__}: {exc}", file=sys.stderr)
        raise
