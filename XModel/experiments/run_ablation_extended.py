"""Run the existing XModel ablation with a larger boosting budget.

This wrapper imports the existing experiment script, overrides only the
in-memory XGBoost regression budget, and invokes the same experiment logic.
It does not edit the training pipeline or the original experiment script.
Results are written to a new timestamped run directory.
"""
from __future__ import annotations

from pathlib import Path
import sys

SCRIPT_PATH = Path(__file__).resolve()
EXPERIMENTS_DIR = SCRIPT_PATH.parent
sys.path.insert(0, str(EXPERIMENTS_DIR))

import run_ablation  # noqa: E402

params = dict(run_ablation.pipeline.REG_PARAMS)
params["n_estimators"] = 2000
params["early_stopping_rounds"] = 50
run_ablation.pipeline.REG_PARAMS = params

print("=" * 78)
print("XMODEL ABLATION — EXTENDED BOOSTING BUDGET")
print("=" * 78)
print("Existing feature engineering: unchanged")
print("Existing vehicle split seeds: unchanged")
print("Model feature groups: unchanged")
print("Maximum estimators: 2000")
print("Early-stopping patience: 50")
print("Production artifacts: untouched")
print()

run_ablation.main()
