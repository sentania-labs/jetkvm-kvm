import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { test } from "node:test";

const source = readFileSync(new URL("../src/utils/dcValues.ts", import.meta.url), "utf8");
const { durationParts, energyParts, valuesView } = await import(
  `data:text/javascript;base64,${Buffer.from(stripTypeScriptTypes(source)).toString("base64")}`
);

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

test("every language names the firmware version the values need", () => {
  const messages = new URL("../localization/messages/", import.meta.url);
  for (const file of readdirSync(messages)) {
    const { dc_values_needs_firmware: text } = JSON.parse(readFileSync(new URL(file, messages)));
    assert.match(text ?? "", /0\.4\.0/, file);
  }
});
