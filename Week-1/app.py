from flask import Flask, request, jsonify
import joblib
import json
import torch
import pandas as pd
from torch import nn
from dotenv import load_dotenv
import os

# ── Load environment variables ─────────────────────────────────────────────
BASE_DIR = os.path.dirname(os.path.abspath(__file__))
load_dotenv(os.path.join(BASE_DIR, "..", ".env"))   # root .env

PORT  = int(os.getenv("WEEK1_API_PORT", 5000))
DEBUG = os.getenv("WEEK1_DEBUG", "false").lower() == "true"

app = Flask(__name__)

scaler   = joblib.load('models/scaler.pkl')
imputer  = joblib.load('models/imputer.pkl')
lr_model = joblib.load('models/lr_model.pkl')

with open('models/feature_columns.json') as f:
    feature_cols = json.load(f)

# ── Rebuild & load PyTorch model ─────────────────────────────────────────────
# nn.Sequential has no memory of its architecture, so we must recreate the
# exact same layers before loading the saved weights (state_dict).
input_features = len(feature_cols)

pt_model = nn.Sequential(
    nn.Linear(input_features, 56), nn.ReLU(),
    nn.Linear(56, 26),             nn.ReLU(),
    nn.Linear(26, 1)
)
pt_model.load_state_dict(torch.load('models/model.pth', weights_only=True))
pt_model.eval()

@app.route('/predict/lr', methods=['POST'])
def predict_lr():
    """
    Expects a flat JSON object with all 42 pre-processed feature keys.
    Example: { "Start_plugin_hour": -1.45, "User_type_Private": 1, ... }
    """
    data = request.get_json(force=True)
    X_input = pd.DataFrame([data])[feature_cols]   # enforce column order
    prediction = lr_model.predict(X_input)
    return jsonify({'prediction': float(prediction[0])})


@app.route('/predict/pytorch', methods=['POST'])
def predict_pytorch():
    """
    Expects { "input": [42 floats in feature_columns.json order] }
    Example: { "input": [-1.45, 1.23, -0.18, ...] }
    """
    data = request.get_json(force=True)
    input_tensor = torch.tensor(data['input'], dtype=torch.float32).unsqueeze(0)
    with torch.no_grad():
        output = pt_model(input_tensor)
    return jsonify({'prediction': output.squeeze().item()})


if __name__ == '__main__':
    app.run(debug=DEBUG, port=PORT)
