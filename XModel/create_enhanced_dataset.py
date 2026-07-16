import pandas as pd
import numpy as np

print("=== Adding Realistic Degradation Patterns to Dataset ===")

# Load original data
df = pd.read_csv('EV_Predictive_Maintenance_Dataset_15min.csv')
df['Timestamp'] = pd.to_datetime(df['Timestamp'])
df = df.sort_values('Timestamp').reset_index(drop=True)
df['RUL_hours'] = df['RUL'] * 0.25

print(f"Original dataset size: {len(df):,}")

# Add realistic degradation patterns
np.random.seed(42)

# 1. Temperature degradation: increases as RUL decreases
# Base temperature + degradation component
base_motor_temp = df['Motor_Temperature'].mean()
base_batt_temp = df['Battery_Temperature'].mean()

# Normalized RUL (0 = failure, 1 = healthy)
rul_norm = df['RUL_hours'] / df['RUL_hours'].max()

# Add degradation: temperature increases as RUL decreases
df['Motor_Temperature'] = base_motor_temp + (1 - rul_norm) * 15 + np.random.normal(0, 2, len(df))
df['Battery_Temperature'] = base_batt_temp + (1 - rul_norm) * 10 + np.random.normal(0, 2, len(df))

# 2. Vibration degradation: increases exponentially near failure
# Vibration stays low until RUL < 30h, then spikes
vibration_base = df['Motor_Vibration'].mean()
vibration_degradation = np.where(
    df['RUL_hours'] < 30,
    vibration_base + np.exp((30 - df['RUL_hours']) / 10) * 0.5,
    vibration_base
)
df['Motor_Vibration'] = vibration_degradation + np.random.normal(0, 0.1, len(df))

# 3. SoH degradation: decreases linearly with RUL
# SoH should correlate with RUL
soh_base = 0.98
df['SoH'] = soh_base * rul_norm + 0.02 + np.random.normal(0, 0.01, len(df))
df['SoH'] = np.clip(df['SoH'], 0, 1)

# 4. Power consumption increases as degradation worsens
power_base = df['Power_Consumption'].mean()
df['Power_Consumption'] = power_base + (1 - rul_norm) * 10 + np.random.normal(0, 3, len(df))

# 5. Brake pad wear increases with usage and near failure
brake_base = df['Brake_Pad_Wear'].mean()
df['Brake_Pad_Wear'] = brake_base + (1 - rul_norm) * 0.3 + np.random.normal(0, 0.05, len(df))

# 6. Motor torque becomes less efficient near failure
torque_base = df['Motor_Torque'].mean()
df['Motor_Torque'] = torque_base * (0.8 + 0.2 * rul_norm) + np.random.normal(0, 5, len(df))

# Save enhanced dataset
df.to_csv('EV_Predictive_Maintenance_Dataset_15min_enhanced.csv', index=False)

print(f"Enhanced dataset saved: EV_Predictive_Maintenance_Dataset_15min_enhanced.csv")

# Verify correlations
print("\n=== Verification: Sensor-RUL Correlations After Enhancement ===")
sensors = ['Motor_Temperature', 'Battery_Temperature', 'Motor_Vibration', 
           'SoH', 'Power_Consumption', 'Brake_Pad_Wear', 'Motor_Torque']
for sensor in sensors:
    corr = df[sensor].corr(df['RUL_hours'])
    print(f"{sensor}: {corr:.4f}")

print(f"\n=== RUL Distribution After Enhancement ===")
print(df['RUL_hours'].describe())
