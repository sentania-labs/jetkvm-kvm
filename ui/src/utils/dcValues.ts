export interface DCPowerOnResult {
  result: "waiting" | "confirmed" | "unconfirmed" | "unknown";
  current: number | null;
  at: string | null;
}

export interface DCExtensionStart {
  number: number;
  kind: "power" | "run" | "watchdog" | "jump" | "other";
  ranSeconds: number | null;
  at: string | null;
}

export interface DCExtensionValues {
  readAt: string | null;
  minVoltage: number | null;
  maxVoltage: number | null;
  maxCurrent: number | null;
  maxCurrentIsLimit: boolean;
  sags: number | null;
  sagNow: boolean | null;
  lastSagAt: string | null;
  energyWh: number | null;
  energySeconds: number | null;
  lastPowerOn: DCPowerOnResult | null;
  unconfirmedPowerOnAt: string | null;
  starts: number | null;
  coldStarts: number | null;
  uptimeSeconds: number | null;
  recentStarts: DCExtensionStart[];
  lastInstall: {
    result: "none" | "jump" | "finished" | "failed" | "unknown";
    starts: number | null;
  } | null;
  sagPercent: number;
  loadThreshold: number;
  loadSeconds: number;
}

export interface DCExtensionState {
  support: "unknown" | "supported" | "unsupported" | "incompatible";
  values: DCExtensionValues | null;
}

// Watt-hours up to 1000, kilowatt-hours from there on. The rounding comes
// first, so that 999.96 is not shown as "1000.0 Wh".
export function energyParts(wattHours: number): { value: string; unit: "Wh" | "kWh" } {
  const small = wattHours.toFixed(1);
  if (Number(small) < 1000) return { value: small, unit: "Wh" };
  return { value: (wattHours / 1000).toFixed(2), unit: "kWh" };
}

// The two units that matter for a length of time; what is smaller is cut off.
export function durationParts(
  seconds: number,
):
  | { unit: "days"; days: number; hours: number }
  | { unit: "hours"; hours: number; minutes: number }
  | { unit: "minutes"; minutes: number }
  | { unit: "seconds"; seconds: number } {
  const minutes = Math.floor(seconds / 60);
  const hours = Math.floor(minutes / 60);
  if (hours >= 24) return { unit: "days", days: Math.floor(hours / 24), hours: hours % 24 };
  if (hours > 0) return { unit: "hours", hours, minutes: minutes % 60 };
  if (minutes > 0) return { unit: "minutes", minutes };
  return { unit: "seconds", seconds: Math.floor(seconds) };
}

// What the section shows: the values, or one line that says why there are none.
export function valuesView(
  state: DCExtensionState,
): "values" | "waiting" | "needs-firmware" | "incompatible" {
  if (state.support === "unsupported") return "needs-firmware";
  if (state.support === "incompatible") return "incompatible";
  return state.support === "supported" && state.values ? "values" : "waiting";
}
