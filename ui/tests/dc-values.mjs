import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { test } from "node:test";

const source = readFileSync(new URL("../src/utils/dcValues.ts", import.meta.url), "utf8");
const { durationParts, energyParts, valuesRead, valuesView } = await import(
  `data:text/javascript;base64,${Buffer.from(stripTypeScriptTypes(source)).toString("base64")}`
);

const clearSource = readFileSync(new URL("../e2e/dc-values-clear.ts", import.meta.url), "utf8");
const { notCleared } = await import(
  `data:text/javascript;base64,${Buffer.from(stripTypeScriptTypes(clearSource)).toString("base64")}`
);

test("the end-to-end check tells a clear from values that went on", () => {
  const before = {
    minVoltage: 11.2,
    maxVoltage: 12.4,
    maxCurrent: 2.1,
    sags: 1,
    energyWh: 40,
    energySeconds: 3600,
  };
  const cleared = {
    minVoltage: 12.0,
    maxVoltage: 12.1,
    maxCurrent: 0.8,
    sags: 0,
    energyWh: 0.02,
    energySeconds: 8,
  };
  assert.deepEqual(notCleared(before, cleared, 9), []);
  assert.deepEqual(
    notCleared(before, { ...cleared, minVoltage: null, maxVoltage: null, maxCurrent: null }, 9),
    [],
  );
  assert.equal(notCleared(before, { ...before, energySeconds: 3609 }, 9).length, 4);
  // Twelve seconds before and after: nothing was cleared, or nobody can tell.
  const young = { ...cleared, energySeconds: 12 };
  assert.notDeepEqual(notCleared(young, young, 12), []);
  for (const left of [
    { energySeconds: 3609 },
    { energyWh: 40 },
    { sags: 1 },
    { minVoltage: 11.2, maxVoltage: 12.4, maxCurrent: 2.1 },
  ]) {
    assert.equal(notCleared(before, { ...cleared, ...left }, 9).length, 1, JSON.stringify(left));
  }
});

test("energy is in Wh up to 1000 and in kWh from there on", () => {
  assert.deepEqual(energyParts(0), { value: "0.0", unit: "Wh" });
  assert.deepEqual(energyParts(12.34), { value: "12.3", unit: "Wh" });
  assert.deepEqual(energyParts(999.9), { value: "999.9", unit: "Wh" });
  assert.deepEqual(energyParts(999.96), { value: "1.00", unit: "kWh" });
  assert.deepEqual(energyParts(1234.567), { value: "1.23", unit: "kWh" });
  assert.deepEqual(energyParts(999999999.999), { value: "1000000.00", unit: "kWh" });
});

test("a length of time shows its two largest units", () => {
  assert.deepEqual(durationParts(0), { unit: "seconds", seconds: 0 });
  assert.deepEqual(durationParts(59), { unit: "seconds", seconds: 59 });
  assert.deepEqual(durationParts(60), { unit: "minutes", minutes: 1 });
  assert.deepEqual(durationParts(3599), { unit: "minutes", minutes: 59 });
  assert.deepEqual(durationParts(3600), { unit: "hours", hours: 1, minutes: 0 });
  assert.deepEqual(durationParts(86399), { unit: "hours", hours: 23, minutes: 59 });
  assert.deepEqual(durationParts(273600), { unit: "days", days: 3, hours: 4 });
});

test("the section says why there are no values", () => {
  const values = { sags: 0 };
  assert.equal(valuesView({ support: "supported", values }), "values");
  assert.equal(valuesView({ support: "supported", values: null }), "waiting");
  assert.equal(valuesView({ support: "unknown", values: null }), "waiting");
  assert.equal(valuesView({ support: "unsupported", values: null }), "needs-firmware");
  assert.equal(valuesView({ support: "incompatible", values: null }), "incompatible");
});

test("no language names a firmware number for the values", () => {
  const messages = new URL("../localization/messages/", import.meta.url);
  for (const file of readdirSync(messages)) {
    const all = Object.entries(JSON.parse(readFileSync(new URL(file, messages))));
    const texts = all.filter(([key]) => /^dc_(values|firmware)_/.test(key));
    assert.ok(texts.length > 40, file);
    for (const [key, text] of texts) assert.doesNotMatch(text, /\d+\.\d+/, `${file} ${key}`);
  }
});

test("a read that fails says so, and a late answer changes nothing", () => {
  const live = { support: "supported", values: { sags: 0 } };
  const none = { read: 0, state: null, error: null };
  const first = valuesRead(none, 1, { state: live });
  assert.deepEqual(first, { read: 1, state: live, error: null });

  const failed = valuesRead(first, 3, { error: new Error("closed") });
  assert.equal(failed.error, "closed");
  assert.equal(valuesRead(failed, 2, { state: live }), failed);
  assert.deepEqual(valuesRead(failed, 4, { state: live }), { read: 4, state: live, error: null });

  // Also when the first read fails. Only a KVM without the method shows nothing.
  assert.equal(valuesRead(none, 1, { error: new Error("closed") }).error, "closed");
  const missing = Object.assign(new Error("Method not found"), { code: -32601 });
  assert.deepEqual(valuesRead(none, 1, { error: missing }), { read: 1, state: null, error: null });
});
