import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { test } from "node:test";

const source = readFileSync(new URL("../e2e/pairing-cleanup.ts", import.meta.url), "utf8");
const outputText = stripTypeScriptTypes(source);
const { pairingCleanup, TEST_CA_NAME } = await import(
  `data:text/javascript;base64,${Buffer.from(outputText).toString("base64")}`
);

const before = { url: "https://api.example.com", appUrl: "https://app.example.com" };
const testCloud = "https://192.0.2.9:4443";
const idle = {
  pairing: { status: "idle" },
  enrollment: { status: "idle" },
  cloud: { url: before.url },
  extraCA: { certificates: [] },
};
const methods = (own, now) =>
  pairingCleanup({ before, ...own }, { ...idle, ...now }).map(c => c.method);

test("a start that was refused leaves the enrollment of somebody else alone", () => {
  const theirs = { enrollment: { status: "pending" } };
  assert.deepEqual(methods({}, theirs), []);
  assert.deepEqual(methods({ cloudUrl: testCloud }, theirs), []);
  assert.deepEqual(methods({}, { pairing: { status: "pending", code: "CCCC-CCCC" } }), []);
});

test("only the own pairing is cancelled", () => {
  const own = { code: "BBBB-BBBB" };
  assert.deepEqual(methods(own, { pairing: { status: "pending", code: "BBBB-BBBB" } }), [
    "cancelCloudPairing",
  ]);
  assert.deepEqual(methods(own, { pairing: { status: "pending", code: "CCCC-CCCC" } }), []);
  assert.deepEqual(methods(own, { enrollment: { status: "pending" } }), []);
});

test("a completed pairing with the test cloud is undone", () => {
  const calls = pairingCleanup(
    { before, code: "BBBB-BBBB", cloudUrl: testCloud },
    {
      ...idle,
      enrollment: { status: "pending", byPairing: true },
      cloud: { url: testCloud },
      extraCA: { certificates: [{ subject: `CN=${TEST_CA_NAME}` }] },
    },
  );
  assert.deepEqual(calls, [
    { method: "cancelCloudEnrollment" },
    { method: "setCloudUrl", params: { apiUrl: before.url, appUrl: before.appUrl } },
    { method: "removeExtraCA" },
  ]);
});

test("what somebody changed meanwhile stays", () => {
  const own = { code: "BBBB-BBBB", cloudUrl: testCloud };
  assert.deepEqual(methods(own, { cloud: { url: "https://their.example" } }), []);
  const certificates = [{ subject: `CN=${TEST_CA_NAME}` }, { subject: "CN=Theirs" }];
  assert.deepEqual(methods(own, { extraCA: { certificates } }), []);
});
