from pathlib import Path

import joblib
import pandas as pd
from sklearn.ensemble import RandomForestRegressor
from sklearn.model_selection import train_test_split


MODEL_PATH = Path(__file__).with_name("rul_model.joblib")


def train(csv_path: str) -> None:
    data = pd.read_csv(csv_path)
    features = data[["battery_temp_c", "battery_voltage", "motor_rpm", "odometer_km"]]
    target = data["rul_percent"]
    x_train, x_test, y_train, y_test = train_test_split(features, target, test_size=0.2, random_state=42)

    model = RandomForestRegressor(n_estimators=120, random_state=42, n_jobs=-1)
    model.fit(x_train, y_train)
    score = model.score(x_test, y_test)
    joblib.dump(model, MODEL_PATH)
    print(f"saved={MODEL_PATH} r2={score:.3f}")


if __name__ == "__main__":
    import argparse

    parser = argparse.ArgumentParser()
    parser.add_argument("csv_path")
    args = parser.parse_args()
    train(args.csv_path)

