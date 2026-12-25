// What the energy counter, the ranges and the sag count were before and after
// a clear. No import, so that a unit test can use it.
export interface Clearable {
  minVoltage: number | null;
  maxVoltage: number | null;
  maxCurrent: number | null;
  sags: number | null;
  energyWh: number | null;
  energySeconds: number | null;
}

// The counter must have covered at least this long before the clear. Only then
// a value from after it cannot be one that simply went on.
export const CLEAR_MIN_SECONDS = 30;

// Names everything in after that was not cleared. sinceClear is the time from
// just before the clear to the reading of after.
export function notCleared(before: Clearable, after: Clearable, sinceClear: number): string[] {
  const left: string[] = [];
  if ((before.energySeconds ?? 0) < CLEAR_MIN_SECONDS || sinceClear > CLEAR_MIN_SECONDS - 5) {
    left.push("nothing can be told: the times are too close together");
  }
  const seconds = after.energySeconds;
  if (seconds === null || seconds > sinceClear + 2) {
    left.push(`the energy covers ${seconds} s, ${sinceClear.toFixed(1)} s after the clear`);
  }
  // Energy per time can at most be what 60 V and 16 A deliver.
  if (after.energyWh === null || after.energyWh > ((sinceClear + 2) * 60 * 16) / 3600) {
    left.push(`the energy is ${after.energyWh} Wh`);
  }
  if (after.sags === null || after.sags > 1 || (after.sags > 0 && before.sags === after.sags)) {
    left.push(`there are ${after.sags} sags`);
  }
  // A new range can only by chance have the same three extremes as the old
  // one, unless nothing moves.
  const flat =
    before.minVoltage !== null &&
    before.maxVoltage !== null &&
    before.maxVoltage - before.minVoltage < 0.1;
  const known = before.minVoltage !== null && before.maxCurrent !== null;
  const same =
    before.minVoltage === after.minVoltage &&
    before.maxVoltage === after.maxVoltage &&
    before.maxCurrent === after.maxCurrent;
  if (known && same && !flat)
    left.push("the voltage range and the highest current are the old ones");
  return left;
}
