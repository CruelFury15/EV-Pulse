"""
EV Predictive Maintenance — Production RUL Pipeline
=====================================================
Dataset  : EV_Predictive_Maintenance_Dataset.csv
Models   : XGBoost Regressor (RUL prediction) +
           XGBoost Classifier (critical failure alert)
Split    : GroupShuffleSplit by Vehicle_ID (no lifecycle leakage)
Saved to : production/
"""

import os
import json
import warnings
import numpy as np
import pandas as pd
import joblib
import xgboost as xgb
from sklearn.model_selection import GroupShuffleSplit, GroupKFold
from sklearn.preprocessing import StandardScaler
from sklearn.metrics import (
    mean_squared_error, mean_absolute_error, r2_score,
    roc_auc_score, f1_score, precision_score,
    recall_score, classification_report,
)
import matplotlib.pyplot as plt
import matplotlib.gridspec as gridspec

warnings.filterwarnings("ignore")
np.random.seed(42)

# ─────────────────────────────────────────────────────────────
# CONFIG
# ─────────────────────────────────────────────────────────────
BASE_DIR          = os.path.dirname(os.path.abspath(__file__))
DATA_PATH         = os.path.join(BASE_DIR, "EV_Predictive_Maintenance_Dataset.csv")
OUTPUT_DIR        = os.path.join(BASE_DIR, "production")
CRITICAL_RUL_H    = 24.0          # alert threshold in hours
SAFETY_MARGIN_H   = 2.0           # conservative buffer applied to critical preds
TEST_SIZE         = 0.20          # fraction of vehicles held out
N_CV_FOLDS        = 5             # GroupKFold folds on training vehicles
ROLLING_WINDOWS   = {"1h": 4, "6h": 24, "24h": 96}   # 15-min steps

# Sensors that show real degradation (validated by correlation analysis)
DEGRADING_SENSORS = [
    "Motor_Temperature", "Battery_Temperature",
    "Motor_Vibration", "SoH", "Brake_Pad_Wear",
]
# Sensors with negligible RUL signal — kept but deprioritised by the model
NOISE_SENSORS = ["Power_Consumption", "Motor_Torque"]

os.makedirs(OUTPUT_DIR, exist_ok=True)


# ─────────────────────────────────────────────────────────────
# STEP 1 — LOAD & VALIDATE
# ─────────────────────────────────────────────────────────────
def load_and_validate(path: str) -> pd.DataFrame:
    print("\n" + "="*60)
    print("STEP 1: LOAD & VALIDATE")
    print("="*60)

    df = pd.read_csv(path)
    df["Timestamp"] = pd.to_datetime(df["Timestamp"])
    df = df.sort_values(["Vehicle_ID", "Timestamp"]).reset_index(drop=True)

    print(f"  Records     : {len(df):,}")
    print(f"  Vehicles    : {df['Vehicle_ID'].nunique()}")
    print(f"  Missing     : {df.isnull().sum().sum()}")
    print(f"  RUL range   : {df['RUL_hours'].min():.2f}h – {df['RUL_hours'].max():.2f}h")

    # Assert no RUL increases within a vehicle lifecycle
    bad = []
    for vid, grp in df.groupby("Vehicle_ID"):
        if (grp["RUL_hours"].diff().dropna() > 0.01).any():
            bad.append(vid)
    if bad:
        raise ValueError(f"RUL increases detected in {len(bad)} vehicles: {bad[:5]}")
    print("  RUL monotonicity check : PASSED")

    # Assert every vehicle reaches failure
    min_rul = df.groupby("Vehicle_ID")["RUL_hours"].min()
    incomplete = (min_rul > 5.0).sum()
    if incomplete > 0:
        print(f"  WARNING: {incomplete} vehicles never reach RUL < 5h")

    print(f"  Complete lifecycles (RUL=0) : {(min_rul == 0).sum()}")
    return df


# ─────────────────────────────────────────────────────────────
# STEP 2 — FEATURE ENGINEERING (per-vehicle, no look-ahead)
# ─────────────────────────────────────────────────────────────
def engineer_features(df: pd.DataFrame) -> pd.DataFrame:
    print("\n" + "="*60)
    print("STEP 2: FEATURE ENGINEERING")
    print("="*60)

    all_sensors = DEGRADING_SENSORS + NOISE_SENSORS
    parts = []

    for vid, grp in df.groupby("Vehicle_ID"):
        grp = grp.sort_values("Timestamp").copy()
        lc_len = len(grp)
        rul_max = grp["RUL_hours"].max()

        # ── Elapsed hours since first observation (production-safe) ──
        # In production you know when the vehicle entered service.
        # This does NOT use RUL_hours in any way.
        first_ts = grp["Timestamp"].iloc[0]
        grp["elapsed_hours"] = (
            (grp["Timestamp"] - first_ts).dt.total_seconds() / 3600
        )

        # ── Rolling statistics (past-only via .shift(1)) ──────────────
        for wname, steps in ROLLING_WINDOWS.items():
            if steps > lc_len:
                continue
            for s in all_sensors:
                base = grp[s].rolling(steps, min_periods=steps)
                grp[f"{s}_mean_{wname}"] = base.mean().shift(1)
                grp[f"{s}_std_{wname}"]  = base.std().shift(1).fillna(0)
                grp[f"{s}_max_{wname}"]  = base.max().shift(1)

        # ── Rate-of-change (lagged, no look-ahead) ────────────────────
        for s in DEGRADING_SENSORS:
            grp[f"{s}_roc_1h"]  = grp[s].diff(4).fillna(0)
            grp[f"{s}_roc_6h"]  = grp[s].diff(24).fillna(0)

        # ── Stress indicators ─────────────────────────────────────────
        grp["motor_temp_stress"]   = np.maximum(0, grp["Motor_Temperature"] - 65)
        grp["battery_temp_stress"] = np.maximum(0, grp["Battery_Temperature"] - 40)
        grp["vibration_stress"]    = np.maximum(0, grp["Motor_Vibration"] - 0.8)

        # ── Interaction features ──────────────────────────────────────
        grp["temp_vib_interaction"] = (
            grp["Motor_Temperature"] * grp["Motor_Vibration"]
        )
        grp["soh_wear_interaction"] = grp["SoH"] * grp["Brake_Pad_Wear"]

        parts.append(grp)

    df_fe = pd.concat(parts, ignore_index=True)

    # Drop rows with NaNs from rolling windows (start of each lifecycle)
    before = len(df_fe)
    df_fe = df_fe.dropna().reset_index(drop=True)
    print(f"  Dropped {before - len(df_fe):,} rows (rolling window warm-up)")
    print(f"  Final shape : {df_fe.shape}")
    return df_fe


# ─────────────────────────────────────────────────────────────
# STEP 3 — VEHICLE-AWARE TRAIN / TEST SPLIT
# ─────────────────────────────────────────────────────────────
def split_by_vehicle(df: pd.DataFrame):
    print("\n" + "="*60)
    print("STEP 3: VEHICLE-AWARE TRAIN/TEST SPLIT")
    print("="*60)

    vehicles = df["Vehicle_ID"].unique()
    gss = GroupShuffleSplit(n_splits=1, test_size=TEST_SIZE, random_state=42)
    train_idx, test_idx = next(gss.split(df, groups=df["Vehicle_ID"]))

    train_df = df.iloc[train_idx].copy()
    test_df  = df.iloc[test_idx].copy()

    # Verify no vehicle overlap
    train_v = set(train_df["Vehicle_ID"].unique())
    test_v  = set(test_df["Vehicle_ID"].unique())
    assert len(train_v & test_v) == 0, "Vehicle leakage between train and test!"

    print(f"  Train : {len(train_df):,} rows | {len(train_v)} vehicles")
    print(f"  Test  : {len(test_df):,} rows  | {len(test_v)} vehicles")
    print(f"  Vehicle overlap : NONE (verified)")

    EXCLUDE = {"Timestamp", "Vehicle_ID", "RUL_hours"}
    feature_cols = [c for c in train_df.columns if c not in EXCLUDE]

    X_train = train_df[feature_cols]
    X_test  = test_df[feature_cols]
    y_train_reg = train_df["RUL_hours"]
    y_test_reg  = test_df["RUL_hours"]
    y_train_cls = (y_train_reg <= CRITICAL_RUL_H).astype(int)
    y_test_cls  = (y_test_reg  <= CRITICAL_RUL_H).astype(int)

    print(f"  Features : {len(feature_cols)}")
    print(f"  Critical in train : {y_train_cls.mean():.1%} | test : {y_test_cls.mean():.1%}")

    return (X_train, X_test, y_train_reg, y_test_reg,
            y_train_cls, y_test_cls, train_df, test_df, feature_cols)


# ─────────────────────────────────────────────────────────────
# STEP 4 — SCALING
# ─────────────────────────────────────────────────────────────
def scale_features(X_train, X_test):
    print("\n" + "="*60)
    print("STEP 4: FEATURE SCALING")
    print("="*60)

    scaler = StandardScaler()
    X_train_s = scaler.fit_transform(X_train)
    X_test_s  = scaler.transform(X_test)

    print(f"  Scaler fit on {X_train_s.shape[0]:,} training rows")
    return X_train_s, X_test_s, scaler


# ─────────────────────────────────────────────────────────────
# STEP 5 — CROSS-VALIDATION (GroupKFold — vehicle-aware)
# ─────────────────────────────────────────────────────────────
def cross_validate(X_train, y_train_reg, y_train_cls,
                   train_df, feature_cols, reg_params, cls_params):
    print("\n" + "="*60)
    print("STEP 5: GROUP K-FOLD CROSS-VALIDATION")
    print("="*60)

    gkf = GroupKFold(n_splits=N_CV_FOLDS)
    groups = train_df["Vehicle_ID"].values

    cv_rmse, cv_mae, cv_r2, cv_auc, cv_f1 = [], [], [], [], []

    for fold, (tr_idx, val_idx) in enumerate(gkf.split(X_train, groups=groups)):
        Xtr, Xval = X_train[tr_idx], X_train[val_idx]
        ytr_r, yval_r = y_train_reg.iloc[tr_idx], y_train_reg.iloc[val_idx]
        ytr_c = (ytr_r <= CRITICAL_RUL_H).astype(int)
        yval_c = (yval_r <= CRITICAL_RUL_H).astype(int)

        # Regressor
        reg_cv = xgb.XGBRegressor(**reg_params, verbosity=0)
        reg_cv.fit(Xtr, ytr_r,
                   eval_set=[(Xval, yval_r)],
                   verbose=False)
        preds_r = np.maximum(reg_cv.predict(Xval), 0)
        cv_rmse.append(np.sqrt(mean_squared_error(yval_r, preds_r)))
        cv_mae.append(mean_absolute_error(yval_r, preds_r))
        cv_r2.append(r2_score(yval_r, preds_r))

        # Classifier
        pw = (ytr_c == 0).sum() / max((ytr_c == 1).sum(), 1)
        cls_cv = xgb.XGBClassifier(**cls_params,
                                    scale_pos_weight=pw, verbosity=0)
        cls_cv.fit(Xtr, ytr_c,
                   eval_set=[(Xval, yval_c)],
                   verbose=False)
        probs = cls_cv.predict_proba(Xval)[:, 1]
        cv_auc.append(roc_auc_score(yval_c, probs))
        preds_c = (probs >= 0.5).astype(int)
        cv_f1.append(f1_score(yval_c, preds_c, zero_division=0))

        print(f"  Fold {fold+1}: RMSE={cv_rmse[-1]:.2f}h  MAE={cv_mae[-1]:.2f}h"
              f"  R²={cv_r2[-1]:.4f}  AUC={cv_auc[-1]:.4f}  F1={cv_f1[-1]:.4f}")

    print(f"\n  CV Summary:")
    print(f"    RMSE : {np.mean(cv_rmse):.2f} ± {np.std(cv_rmse):.2f} h")
    print(f"    MAE  : {np.mean(cv_mae):.2f} ± {np.std(cv_mae):.2f} h")
    print(f"    R²   : {np.mean(cv_r2):.4f} ± {np.std(cv_r2):.4f}")
    print(f"    AUC  : {np.mean(cv_auc):.4f} ± {np.std(cv_auc):.4f}")
    print(f"    F1   : {np.mean(cv_f1):.4f} ± {np.std(cv_f1):.4f}")

    return {
        "rmse": (np.mean(cv_rmse), np.std(cv_rmse)),
        "mae":  (np.mean(cv_mae),  np.std(cv_mae)),
        "r2":   (np.mean(cv_r2),   np.std(cv_r2)),
        "auc":  (np.mean(cv_auc),  np.std(cv_auc)),
        "f1":   (np.mean(cv_f1),   np.std(cv_f1)),
    }


# ─────────────────────────────────────────────────────────────
# STEP 6 — TRAIN FINAL MODELS
# ─────────────────────────────────────────────────────────────
def train_final_models(X_train_s, X_test_s,
                       y_train_reg, y_test_reg,
                       y_train_cls, y_test_cls,
                       reg_params, cls_params):
    print("\n" + "="*60)
    print("STEP 6: FINAL MODEL TRAINING")
    print("="*60)

    # ── Regression ───────────────────────────────────────────
    print("  Training regressor …")
    reg_model = xgb.XGBRegressor(**reg_params, verbosity=0)
    reg_model.fit(
        X_train_s, y_train_reg,
        eval_set=[(X_train_s, y_train_reg), (X_test_s, y_test_reg)],
        verbose=False,
    )
    reg_preds = np.maximum(reg_model.predict(X_test_s), 0)

    rmse = np.sqrt(mean_squared_error(y_test_reg, reg_preds))
    mae  = mean_absolute_error(y_test_reg, reg_preds)
    r2   = r2_score(y_test_reg, reg_preds)

    # Train RMSE to check over/underfitting
    train_preds_r = np.maximum(reg_model.predict(X_train_s), 0)
    train_rmse    = np.sqrt(mean_squared_error(y_train_reg, train_preds_r))

    print(f"\n  Regression Results:")
    print(f"    Train RMSE : {train_rmse:.2f}h")
    print(f"    Test  RMSE : {rmse:.2f}h")
    print(f"    Test  MAE  : {mae:.2f}h")
    print(f"    Test  R²   : {r2:.4f}")
    gap = rmse - train_rmse
    if gap > 5:
        print(f"    WARNING: Train/test gap = {gap:.2f}h → possible overfitting")
    elif r2 < 0.7:
        print(f"    WARNING: R² = {r2:.4f} → possible underfitting")
    else:
        print(f"    Train/test gap = {gap:.2f}h → fit looks healthy")

    # MAE breakdown by RUL range
    print(f"\n  MAE by RUL range:")
    for lo, hi in [(0,12),(12,24),(24,48),(48,75),(75,150)]:
        mask = (y_test_reg >= lo) & (y_test_reg < hi)
        if mask.sum() > 0:
            m = mean_absolute_error(y_test_reg[mask], reg_preds[mask])
            print(f"    {lo:>3}-{hi:<3}h (n={mask.sum():>5,}): MAE = {m:.2f}h")

    # ── Classification ────────────────────────────────────────
    print("\n  Training classifier …")
    pos_weight = (y_train_cls == 0).sum() / max((y_train_cls == 1).sum(), 1)
    cls_model = xgb.XGBClassifier(**cls_params,
                                   scale_pos_weight=pos_weight, verbosity=0)
    cls_model.fit(
        X_train_s, y_train_cls,
        eval_set=[(X_train_s, y_train_cls), (X_test_s, y_test_cls)],
        verbose=False,
    )
    cls_probs = cls_model.predict_proba(X_test_s)[:, 1]
    auc = roc_auc_score(y_test_cls, cls_probs)

    print(f"\n  Classification Results (threshold=0.5):")
    print(f"    ROC-AUC : {auc:.4f}")
    print(classification_report(y_test_cls,
                                 (cls_probs >= 0.5).astype(int),
                                 target_names=["Normal","Critical"],
                                 zero_division=0))

    return reg_model, cls_model, reg_preds, cls_probs, rmse, mae, r2, auc


# ─────────────────────────────────────────────────────────────
# STEP 7 — THRESHOLD OPTIMISATION
# ─────────────────────────────────────────────────────────────
def optimise_threshold(y_test_cls, cls_probs):
    print("\n" + "="*60)
    print("STEP 7: THRESHOLD OPTIMISATION")
    print("="*60)

    from sklearn.metrics import precision_recall_curve
    prec, rec, thresholds = precision_recall_curve(y_test_cls, cls_probs)
    f1s = 2 * prec * rec / (prec + rec + 1e-9)
    best_idx = np.argmax(f1s)
    opt_thresh = float(thresholds[best_idx]) if best_idx < len(thresholds) else 0.5

    print(f"  {'Threshold':<12} {'Precision':<12} {'Recall':<12} {'F1':<12} {'Alerts':>8}")
    print("  " + "-"*58)
    for t in sorted({0.3, 0.4, 0.5, round(opt_thresh, 4)}):
        p = (cls_probs >= t).astype(int)
        pr = precision_score(y_test_cls, p, zero_division=0)
        re = recall_score(y_test_cls, p, zero_division=0)
        f1 = f1_score(y_test_cls, p, zero_division=0)
        print(f"  {t:<12.4f} {pr:<12.2%} {re:<12.2%} {f1:<12.2%} {p.sum():>8,}")
    print(f"\n  Optimal threshold : {opt_thresh:.4f}  (max F1 = {f1s[best_idx]:.4f})")
    return opt_thresh


# ─────────────────────────────────────────────────────────────
# STEP 8 — HYBRID ALERT SYSTEM
# ─────────────────────────────────────────────────────────────
def hybrid_alerts(reg_preds, cls_probs, opt_thresh, y_test_cls, y_test_reg):
    print("\n" + "="*60)
    print("STEP 8: HYBRID ALERT SYSTEM")
    print("="*60)

    # Conservative regression prediction for critical cases
    cls_flags = (cls_probs >= opt_thresh).astype(bool)
    conservative_preds = np.where(
        cls_flags,
        np.maximum(reg_preds - SAFETY_MARGIN_H, 0),
        reg_preds,
    )

    # Alert if EITHER classifier flags OR regression predicts <= threshold
    alerts = (cls_flags) | (conservative_preds <= CRITICAL_RUL_H)
    actual = y_test_cls.astype(bool).values

    tp = (alerts & actual).sum()
    fp = (alerts & ~actual).sum()
    fn = (~alerts & actual).sum()

    prec = tp / max(tp + fp, 1)
    rec  = tp / max(tp + fn, 1)
    f1   = 2 * prec * rec / max(prec + rec, 1e-9)

    print(f"  Total alerts   : {alerts.sum():,} / {len(alerts):,} ({alerts.mean():.1%})")
    print(f"  True positives : {tp:,}")
    print(f"  False alarms   : {fp:,}")
    print(f"  Missed failures: {fn:,}")
    print(f"  Precision      : {prec:.2%}")
    print(f"  Recall         : {rec:.2%}")
    print(f"  F1             : {f1:.4f}")

    return alerts, prec, rec, f1


# ─────────────────────────────────────────────────────────────
# STEP 9 — DIAGNOSTICS & PLOTS
# ─────────────────────────────────────────────────────────────
def plot_diagnostics(y_test_reg, reg_preds, cls_probs,
                     y_test_cls, feature_cols, reg_model, cls_model):
    print("\n" + "="*60)
    print("STEP 9: DIAGNOSTICS")
    print("="*60)

    residuals = y_test_reg.values - reg_preds

    fig = plt.figure(figsize=(18, 12))
    gs  = gridspec.GridSpec(2, 3, figure=fig, hspace=0.4, wspace=0.35)

    # 1. Actual vs Predicted
    ax1 = fig.add_subplot(gs[0, 0])
    ax1.scatter(y_test_reg, reg_preds, alpha=0.15, s=6, color="steelblue")
    lim = max(y_test_reg.max(), reg_preds.max())
    ax1.plot([0, lim], [0, lim], "r--", lw=1.5)
    ax1.set_xlabel("Actual RUL (h)")
    ax1.set_ylabel("Predicted RUL (h)")
    ax1.set_title("Actual vs Predicted")

    # 2. Residual vs Predicted
    ax2 = fig.add_subplot(gs[0, 1])
    ax2.scatter(reg_preds, residuals, alpha=0.15, s=6, color="coral")
    ax2.axhline(0, color="red", linestyle="--", lw=1.5)
    ax2.set_xlabel("Predicted RUL (h)")
    ax2.set_ylabel("Residual (h)")
    ax2.set_title("Residual vs Predicted")

    # 3. Residual distribution
    ax3 = fig.add_subplot(gs[0, 2])
    ax3.hist(residuals, bins=60, edgecolor="black", color="mediumseagreen")
    ax3.axvline(0, color="red", linestyle="--")
    ax3.set_xlabel("Residual (h)")
    ax3.set_title("Residual Distribution")

    # 4. MAE by RUL range
    ax4 = fig.add_subplot(gs[1, 0])
    ranges = [(0,12),(12,24),(24,48),(48,75),(75,150)]
    labels, errs = [], []
    for lo, hi in ranges:
        mask = (y_test_reg >= lo) & (y_test_reg < hi)
        if mask.sum() > 0:
            labels.append(f"{lo}-{hi}h")
            errs.append(mean_absolute_error(y_test_reg[mask], reg_preds[mask]))
    ax4.bar(labels, errs, color="steelblue")
    ax4.set_xlabel("RUL Range")
    ax4.set_ylabel("MAE (h)")
    ax4.set_title("MAE by RUL Range")
    ax4.tick_params(axis="x", rotation=30)

    # 5. Top 15 regression feature importance
    ax5 = fig.add_subplot(gs[1, 1])
    imp_reg = pd.Series(reg_model.feature_importances_, index=feature_cols)
    imp_reg.nlargest(15).sort_values().plot.barh(ax=ax5, color="lightcoral")
    ax5.set_title("Top 15 Features (Regressor)")
    ax5.set_xlabel("Importance")

    # 6. ROC curve proxy — probability distribution
    ax6 = fig.add_subplot(gs[1, 2])
    ax6.hist(cls_probs[y_test_cls == 0], bins=40, alpha=0.6,
             label="Normal", color="steelblue")
    ax6.hist(cls_probs[y_test_cls == 1], bins=40, alpha=0.6,
             label="Critical", color="coral")
    ax6.set_xlabel("Predicted Probability")
    ax6.set_title("Classifier Score Distribution")
    ax6.legend()

    plt.suptitle("EV RUL Pipeline — Diagnostics", fontsize=14, fontweight="bold")
    plot_path = os.path.join(OUTPUT_DIR, "diagnostics.png")
    plt.savefig(plot_path, dpi=120, bbox_inches="tight")
    plt.close()
    print(f"  Saved → {plot_path}")


# ─────────────────────────────────────────────────────────────
# STEP 10 — SAVE ARTEFACTS
# ─────────────────────────────────────────────────────────────
def save_artefacts(reg_model, cls_model, scaler,
                   feature_cols, opt_thresh,
                   rmse, mae, r2, auc,
                   prec, rec, f1_hybrid, cv_results):
    print("\n" + "="*60)
    print("STEP 10: SAVING ARTEFACTS")
    print("="*60)

    joblib.dump(reg_model,    os.path.join(OUTPUT_DIR, "reg_model.pkl"))
    joblib.dump(cls_model,    os.path.join(OUTPUT_DIR, "cls_model.pkl"))
    joblib.dump(scaler,       os.path.join(OUTPUT_DIR, "scaler.pkl"))

    metadata = {
        "pipeline_version"    : "1.0.0",
        "critical_threshold_h": CRITICAL_RUL_H,
        "safety_margin_h"     : SAFETY_MARGIN_H,
        "optimal_cls_threshold": opt_thresh,
        "feature_columns"     : feature_cols,
        "n_features"          : len(feature_cols),
        "test_performance": {
            "regression": {"rmse": rmse, "mae": mae, "r2": r2},
            "classification": {
                "roc_auc": auc,
                "hybrid_precision": prec,
                "hybrid_recall": rec,
                "hybrid_f1": f1_hybrid,
            },
        },
        "cv_performance": {
            "rmse_mean": cv_results["rmse"][0],
            "rmse_std" : cv_results["rmse"][1],
            "mae_mean" : cv_results["mae"][0],
            "mae_std"  : cv_results["mae"][1],
            "r2_mean"  : cv_results["r2"][0],
            "r2_std"   : cv_results["r2"][1],
            "auc_mean" : cv_results["auc"][0],
            "auc_std"  : cv_results["auc"][1],
        },
    }
    meta_path = os.path.join(OUTPUT_DIR, "metadata.json")
    with open(meta_path, "w") as f:
        json.dump(metadata, f, indent=2)

    print(f"  reg_model.pkl    → {OUTPUT_DIR}/")
    print(f"  cls_model.pkl    → {OUTPUT_DIR}/")
    print(f"  scaler.pkl       → {OUTPUT_DIR}/")
    print(f"  metadata.json    → {OUTPUT_DIR}/")


# ─────────────────────────────────────────────────────────────
# HYPERPARAMETERS
# ─────────────────────────────────────────────────────────────
# Tuned for:
#   - n_estimators + early stopping  → avoids overfitting from too many trees
#   - max_depth=5                    → enough capacity without memorising noise
#   - min_child_weight=5             → prevents splits on tiny leaf populations
#   - subsample/colsample=0.8        → row & column bagging (regularisation)
#   - reg_alpha / reg_lambda         → L1 + L2 weight regularisation
#   - learning_rate=0.05             → slow learning, better generalisation

REG_PARAMS = {
    "objective"       : "reg:squarederror",
    "n_estimators"    : 600,
    "learning_rate"   : 0.05,
    "max_depth"       : 5,
    "min_child_weight": 5,
    "subsample"       : 0.8,
    "colsample_bytree": 0.8,
    "reg_alpha"       : 0.1,
    "reg_lambda"      : 1.0,
    "tree_method"     : "hist",
    "random_state"    : 42,
    "early_stopping_rounds": 30,
    "eval_metric"     : "rmse",
}

CLS_PARAMS = {
    "objective"       : "binary:logistic",
    "n_estimators"    : 600,
    "learning_rate"   : 0.05,
    "max_depth"       : 5,
    "min_child_weight": 5,
    "subsample"       : 0.8,
    "colsample_bytree": 0.8,
    "reg_alpha"       : 0.1,
    "reg_lambda"      : 1.0,
    "tree_method"     : "hist",
    "random_state"    : 42,
    "early_stopping_rounds": 30,
    "eval_metric"     : "logloss",
}


# ─────────────────────────────────────────────────────────────
# MAIN
# ─────────────────────────────────────────────────────────────
def main():
    print("\n" + "="*60)
    print("  EV PREDICTIVE MAINTENANCE — RUL PIPELINE v1.0")
    print("="*60)

    # 1. Load
    df = load_and_validate(DATA_PATH)

    # 2. Feature engineering
    df_fe = engineer_features(df)

    # 3. Split
    (X_train, X_test,
     y_train_reg, y_test_reg,
     y_train_cls, y_test_cls,
     train_df, test_df,
     feature_cols) = split_by_vehicle(df_fe)

    # 4. Scale
    X_train_s, X_test_s, scaler = scale_features(X_train, X_test)

    # 5. Cross-validate
    cv_results = cross_validate(
        X_train_s, y_train_reg, y_train_cls,
        train_df, feature_cols, REG_PARAMS, CLS_PARAMS,
    )

    # 6. Train final models
    (reg_model, cls_model,
     reg_preds, cls_probs,
     rmse, mae, r2, auc) = train_final_models(
        X_train_s, X_test_s,
        y_train_reg, y_test_reg,
        y_train_cls, y_test_cls,
        REG_PARAMS, CLS_PARAMS,
    )

    # 7. Optimise threshold
    opt_thresh = optimise_threshold(y_test_cls, cls_probs)

    # 8. Hybrid alerts
    alerts, prec, rec, f1_hybrid = hybrid_alerts(
        reg_preds, cls_probs, opt_thresh, y_test_cls, y_test_reg,
    )

    # 9. Diagnostics
    plot_diagnostics(
        y_test_reg, reg_preds, cls_probs,
        y_test_cls, feature_cols, reg_model, cls_model,
    )

    # 10. Save
    save_artefacts(
        reg_model, cls_model, scaler,
        feature_cols, opt_thresh,
        rmse, mae, r2, auc,
        prec, rec, f1_hybrid, cv_results,
    )

    print("\n" + "="*60)
    print("  PIPELINE COMPLETE")
    print("="*60)
    print(f"  RMSE      : {rmse:.2f}h")
    print(f"  MAE       : {mae:.2f}h")
    print(f"  R²        : {r2:.4f}")
    print(f"  ROC-AUC   : {auc:.4f}")
    print(f"  Hybrid F1 : {f1_hybrid:.4f}")
    print(f"  Artefacts → {OUTPUT_DIR}/")


if __name__ == "__main__":
    main()
