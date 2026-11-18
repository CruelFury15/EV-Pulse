import React from "react";

export default function Sparkline({
  values = [],
  color = "#166534",
}) {
  const width = 160;
  const height = 44;
  const padding = 4;

  const data = values
    .map(Number)
    .filter(Number.isFinite);

  // No historical readings available.
  if (data.length === 0) {
    return (
      <div className="sparkline-empty">
        Collecting data...
      </div>
    );
  }

  const min = Math.min(...data);
  const max = Math.max(...data);
  const span = max - min || 1;

  const coordinates = data.map((value, index) => ({
    x:
      data.length === 1
        ? width / 2
        : padding +
          (index / (data.length - 1)) *
            (width - padding * 2),

    y:
      height -
      padding -
      ((value - min) / span) *
        (height - padding * 2),
  }));

  const path = coordinates
    .map(
      (point, index) =>
        `${index === 0 ? "M" : "L"} ${point.x.toFixed(1)} ${point.y.toFixed(1)}`
    )
    .join(" ");

  return (
    <svg
      className="sparkline"
      viewBox={`0 0 ${width} ${height}`}
      role="img"
      aria-label={`Telemetry trend with ${data.length} readings`}
    >
      {data.length === 1 ? (
        <circle
          cx={coordinates[0].x}
          cy={coordinates[0].y}
          r="3"
          fill={color}
        />
      ) : (
        <path
          d={path}
          fill="none"
          stroke={color}
          strokeWidth="2.5"
          strokeLinecap="round"
          strokeLinejoin="round"
        />
      )}
    </svg>
  );
}
