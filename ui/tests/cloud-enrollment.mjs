import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { test } from "node:test";

const source = readFileSync(new URL("../src/utils/cloudEnrollment.ts", import.meta.url), "utf8");
const outputText = stripTypeScriptTypes(source);
const { cloudHost, cloudWasReached, countdown, normalizeUserCode, secondsLeft } = await import(
  `data:text/javascript;base64,${Buffer.from(outputText).toString("base64")}`
);

test("a code is sent the way the device shows it, however it was typed", () => {
  assert.equal(normalizeUserCode("BKRT-MQXZ"), "BKRT-MQXZ");
  assert.equal(normalizeUserCode(" bkrtmqxz "), "BKRT-MQXZ");
  assert.equal(normalizeUserCode("bkrt mqxz"), "BKRT-MQXZ");
  assert.equal(normalizeUserCode("bkrt\u2013mqxz"), "BKRT-MQXZ");
});

test("a code of another length is sent without a dash, and an empty one stays empty", () => {
  assert.equal(normalizeUserCode("bkrt-mq"), "BKRTMQ");
  assert.equal(normalizeUserCode(" - "), "");
});

test("the time left rounds up, stops at zero and is zero without an expiry", () => {
  const now = Date.parse("2026-01-01T00:00:00Z");
  assert.equal(secondsLeft("2026-01-01T00:14:31.200Z", now), 872);
  assert.equal(secondsLeft("2025-12-31T23:59:00Z", now), 0);
  assert.equal(secondsLeft(undefined, now), 0);
  assert.equal(secondsLeft("not a date", now), 0);
});

test("the countdown shows minutes and seconds, and hours for a long lifetime", () => {
  assert.equal(countdown(872), "14:32");
  assert.equal(countdown(59), "00:59");
  assert.equal(countdown(0), "00:00");
  assert.equal(countdown(86400), "24:00:00");
  assert.equal(countdown(7 * 86400), "168:00:00");
  assert.equal(countdown(3723), "1:02:03");
});

test("the cloud is named by the host of its app, then of its API", () => {
  assert.equal(
    cloudHost("https://cloud.example.com", "https://api.cloud.example.com"),
    "cloud.example.com",
  );
  assert.equal(
    cloudHost("", "https://api.cloud.example.com:8443/v1"),
    "api.cloud.example.com:8443",
  );
  assert.equal(cloudHost("", "not a url"), "not a url");
});

test("only a request that never got to the cloud is a network failure", () => {
  assert.equal(cloudWasReached("failed to reach the cloud: dial tcp: no route to host"), false);
  assert.equal(cloudWasReached(undefined), false);
  assert.equal(cloudWasReached("the cloud already has this device"), true);
  assert.equal(cloudWasReached("the cloud refused the enrollment: status 429"), true);
});
