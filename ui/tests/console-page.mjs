import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import { test } from "node:test";

import { CONSOLE_PAGE_MODES, consolePageMode } from "../src/utils/consolePage.ts";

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
