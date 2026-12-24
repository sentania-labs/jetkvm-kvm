import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import { test } from "node:test";

import { CONSOLE_PAGE_MODES, consolePageMode, writeConsolePage } from "../src/utils/consolePage.ts";

test("the select offers off first, then swipe and rotate", () => {
  assert.deepEqual([...CONSOLE_PAGE_MODES], ["off", "swipe", "rotate"]);
});

test("the mode of the device is the mode of the select", () => {
  for (const mode of CONSOLE_PAGE_MODES) {
    assert.equal(consolePageMode({ mode }), mode);
  }
});

test("an answer without a mode this UI knows reads as off", () => {
  for (const result of [
    { mode: "always" },
    { mode: "" },
    { mode: 1 },
    {},
    null,
    undefined,
    "rotate",
  ]) {
    assert.equal(consolePageMode(result), "off");
  }
});

test("each mode has a label and a help text in each language", () => {
  const directory = new URL("../localization/messages/", import.meta.url);
  for (const file of readdirSync(directory)) {
    const messages = JSON.parse(readFileSync(new URL(file, directory), "utf8"));
    for (const mode of CONSOLE_PAGE_MODES) {
      for (const key of [
        `hardware_console_page_${mode}`,
        `hardware_console_page_${mode}_description`,
      ]) {
        assert.ok(messages[key], `${file} has no ${key}`);
      }
    }
  }
});

test("the settings page takes its texts by mode", () => {
  const route = readFileSync(
    new URL("../src/routes/devices.$id.settings.hardware.tsx", import.meta.url),
    "utf8",
  );
  for (const mode of CONSOLE_PAGE_MODES) {
    assert.match(route, new RegExp(`${mode}: m\\.hardware_console_page_${mode},`));
    assert.match(route, new RegExp(`${mode}: m\\.hardware_console_page_${mode}_description,`));
  }
});

// The select as the settings page drives it: it shows what show() gave it.
function select(initial, send) {
  const state = { shown: initial, sent: [], succeeded: 0, failures: [] };
  const io = {
    send: mode => {
      state.sent.push(mode);
      return send(mode);
    },
    show: mode => {
      state.shown = mode;
    },
    succeeded: () => {
      state.succeeded++;
    },
    failed: error => {
      state.failures.push(error);
    },
  };
  return { state, choose: mode => writeConsolePage(mode, io) };
}

test("a mode that the device took is shown", async () => {
  const { state, choose } = select("rotate", async () => null);
  await choose("off");
  assert.deepEqual(state, { shown: "off", sent: ["off"], succeeded: 1, failures: [] });
});

test("a mode is not shown before the device took it", async () => {
  let answer;
  const { state, choose } = select(
    "rotate",
    () =>
      new Promise(resolve => {
        answer = resolve;
      }),
  );
  const chosen = choose("off");
  assert.equal(state.shown, "rotate");
  answer(null);
  await chosen;
  assert.equal(state.shown, "off");
});

test("a mode that was not sent is not shown, and the person sees the failure", async () => {
  // The data channel is closed: nothing goes to the device.
  const { state, choose } = select("rotate", async () => "Unknown error");
  await choose("off");
  assert.deepEqual(state, {
    shown: "rotate",
    sent: ["off"],
    succeeded: 0,
    failures: ["Unknown error"],
  });
});

test("a mode that the device refused is not shown", async () => {
  const { state, choose } = select("swipe", async () => "failed to save config");
  await choose("rotate");
  assert.equal(state.shown, "swipe");
  assert.deepEqual(state.failures, ["failed to save config"]);
  assert.equal(state.succeeded, 0);
});

test("a send that throws is a failure", async () => {
  const { state, choose } = select("swipe", async () => {
    throw new Error("the channel closed");
  });
  await choose("off");
  assert.equal(state.shown, "swipe");
  assert.deepEqual(state.failures, ["the channel closed"]);
});

test("the settings page writes the mode this way, and reports a request that was not sent", () => {
  const route = readFileSync(
    new URL("../src/routes/devices.$id.settings.hardware.tsx", import.meta.url),
    "utf8",
  );
  assert.match(route, /writeConsolePage\(mode, \{/);
  assert.match(route, /if \(!sent\) resolve\(m\.unknown_error\(\)\)/);
  // No value goes into the select before the device answers.
  assert.doesNotMatch(route, /setConsolePage\(mode\)/);
});
