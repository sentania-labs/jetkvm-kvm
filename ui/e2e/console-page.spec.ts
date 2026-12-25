import { test, expect, type Page } from "@playwright/test";

import {
  callJsonRpc,
  ensureLocalAuthMode,
  rebootAndReconnect,
  selectOption,
  openSelect,
  skipWithoutDeviceShell,
  skipWithoutRpc,
  sshExec,
  waitForDecodedFrames,
  waitForVideoStream,
  waitForWebRTCReady,
} from "./helpers";

// The console page of the built-in display: a still of the connected
// computer's screen. The setting has three modes. Nothing but a shell on the
// device tells which page the display shows, so the cases that watch the
// display read the device log and carry @ssh.

type Mode = "off" | "swipe" | "rotate";

const MODES: { mode: Mode; label: string; help: string }[] = [
  { mode: "off", label: "Off", help: "No still on the display." },
  {
    mode: "swipe",
    label: "Show on swipe",
    help: "Swipe right on the home page for a still of the connected computer. Touching it sends Escape to wake the screen.",
  },
  {
    mode: "rotate",
    label: "Rotate with the home page",
    help: "Alternates the home page with a still of the connected computer. Touching it sends Escape to wake the screen.",
  },
];

// In rotate mode the home page and the console page each stay up this long.
const ROTATE_INTERVAL_MS = 15_000;

const DEVICE_LOG_PATH = "/userdata/jetkvm/last.log";
const TO_CONSOLE_PAGE = "rotation: to the console page";
const TO_HOME_PAGE = "rotation: to the main screen";
const SHOWING_BEGINS = "showing begins";

async function start(page: Page): Promise<Mode> {
  await page.goto("/");
  await page.waitForLoadState("networkidle");
  await ensureLocalAuthMode(page, { mode: "noPassword" });
  await waitForWebRTCReady(page);
  await skipWithoutRpc(page, "getConsolePage", "console page");
  return await getMode(page);
}

async function getMode(page: Page): Promise<Mode> {
  return ((await callJsonRpc(page, "getConsolePage")) as { mode: Mode }).mode;
}

async function setMode(page: Page, mode: string) {
  await callJsonRpc(page, "setConsolePage", { params: { mode } });
}

async function restoreMode(page: Page, mode: Mode) {
  await callJsonRpc(page, "setConsolePage", { params: { mode } }).catch(() => {});
}

async function openHardwareSettings(page: Page) {
  await page.goto("/settings/hardware");
  await page.waitForLoadState("networkidle");
  await waitForWebRTCReady(page);
  const row = page
    .locator("label")
    .filter({ has: page.getByText("Console page", { exact: true }) });
  return { row, select: row.getByRole("combobox") };
}

// The page rotates and takes stills only while the display is lit. Keeps the
// display lit for the test and returns what puts the settings back.
async function keepDisplayLit(page: Page): Promise<() => Promise<void>> {
  const backlight = (await callJsonRpc(page, "getBacklightSettings")) as {
    max_brightness: number;
  };
  const schedule = (await callJsonRpc(page, "getDisplaySchedule")) as {
    dim: { enabled: boolean };
    off: { enabled: boolean };
  };
  await callJsonRpc(page, "setDisplaySchedule", {
    params: {
      ...schedule,
      dim: { ...schedule.dim, enabled: false },
      off: { ...schedule.off, enabled: false },
    },
  });
  await callJsonRpc(page, "setBacklightSettings", {
    params: { max_brightness: backlight.max_brightness || 64, dim_after: 0, off_after: 0 },
  });
  return async () => {
    await callJsonRpc(page, "setBacklightSettings", { params: backlight }).catch(() => {});
    await callJsonRpc(page, "setDisplaySchedule", { params: schedule }).catch(() => {});
  };
}

async function logLines(text: string): Promise<number> {
  const output = await sshExec(
    `sh -lc "grep -F -c -- \\"${text}\\" ${DEVICE_LOG_PATH} 2>/dev/null || true"`,
    true,
  );
  return Number.parseInt(output.trim() || "0", 10);
}

async function framesDecoded(page: Page): Promise<number> {
  return page.evaluate(
    async () => (await window.__kvmTestHooks?.getInboundVideoStats())?.framesDecoded ?? 0,
  );
}

test.describe("Console page", () => {
  test("the setting offers three modes, saves the chosen one and keeps it over a reload", async ({
    page,
  }) => {
    test.setTimeout(90_000);
    const original = await start(page);

    try {
      await setMode(page, "off");
      let { row, select } = await openHardwareSettings(page);
      await expect(select).toHaveAttribute("data-value", "off");
      await expect(row).toContainText(MODES[0].help);

      const list = await openSelect(select);
      await expect(list.locator('[role="option"]')).toHaveText(MODES.map(({ label }) => label));
      await page.keyboard.press("Escape");

      for (const { mode, help } of [MODES[1], MODES[2]]) {
        await selectOption(select, mode);
        await expect(select).toHaveAttribute("data-value", mode);
        await expect(row).toContainText(help);
        await expect(page.getByText("Console page updated successfully").first()).toBeVisible();
        expect(await getMode(page), `the device saved ${mode}`).toBe(mode);
      }

      ({ row, select } = await openHardwareSettings(page));
      await expect(select, "the mode after a reload").toHaveAttribute("data-value", "rotate");
      await expect(row).toContainText(MODES[2].help);

      await selectOption(select, "off");
      await expect(select).toHaveAttribute("data-value", "off");
      await expect.poll(() => getMode(page), { message: "the device saved off" }).toBe("off");
    } finally {
      await restoreMode(page, original);
    }
  });

  test("a mode that does not exist is refused", async ({ page }) => {
    const original = await start(page);

    try {
      await setMode(page, "swipe");
      for (const mode of ["sideways", "", "Rotate"]) {
        await expect(setMode(page, mode), `mode ${JSON.stringify(mode)}`).rejects.toThrow(
          /console page mode must be/,
        );
      }
      expect(await getMode(page), "the mode after the refused ones").toBe("swipe");
    } finally {
      await restoreMode(page, original);
    }
  });

  test("the setting survives a reboot", async ({ page }) => {
    test.setTimeout(240_000);
    const original = await start(page);
    const mode: Mode = original === "swipe" ? "rotate" : "swipe";

    try {
      await setMode(page, mode);
      await rebootAndReconnect(page);
      expect(await getMode(page), "the mode after the reboot").toBe(mode);
    } finally {
      await restoreMode(page, original);
    }
  });

  test("a viewer's video keeps playing while the display takes its stills", async ({ page }) => {
    test.setTimeout(180_000);
    const original = await start(page);
    const restoreDisplay = await keepDisplayLit(page);

    try {
      await setMode(page, "off");
      await waitForVideoStream(page);
      await waitForDecodedFrames(page);

      for (const { mode } of [MODES[2], MODES[1], MODES[0], MODES[2]]) {
        await setMode(page, mode);
        await waitForDecodedFrames(page, 5_000);
      }

      // Rotate is set. In two intervals the console page comes up at least
      // once and takes its still from the video that this viewer watches.
      // The browser decodes new frames in every part of that time.
      const until = Date.now() + 2 * ROTATE_INTERVAL_MS + 5_000;
      while (Date.now() < until) {
        const before = await framesDecoded(page);
        await page.waitForTimeout(2_500);
        expect(
          await framesDecoded(page),
          "frames decoded in 2.5 s while the page rotates",
        ).toBeGreaterThan(before);
      }
      expect(
        await page.evaluate(() => window.__kvmTestHooks?.isVideoStreamActive()),
        "the video stream after the stills",
      ).toBe(true);
    } finally {
      await restoreMode(page, original);
      await restoreDisplay();
    }
  });

  test("rotate brings the console page up and takes it away, off never shows it @ssh", async ({
    page,
  }) => {
    test.setTimeout(240_000);
    await skipWithoutDeviceShell();
    const original = await start(page);
    const originalLevel = (await callJsonRpc(page, "getDefaultLogLevel")) as string;
    const restoreDisplay = await keepDisplayLit(page);

    try {
      // The page tells what it does at debug level.
      await setMode(page, "off");
      await callJsonRpc(page, "setDefaultLogLevel", { level: "DEBUG" });

      const shown = await logLines(TO_CONSOLE_PAGE);
      const left = await logLines(TO_HOME_PAGE);
      await setMode(page, "rotate");
      await expect
        .poll(() => logLines(TO_CONSOLE_PAGE), {
          message: "rotate shows the console page (the display must be on its home page for this)",
          timeout: 3 * ROTATE_INTERVAL_MS,
          intervals: [2_000],
        })
        .toBeGreaterThan(shown);
      await expect
        .poll(() => logLines(TO_HOME_PAGE), {
          message: "rotate goes back to the home page",
          timeout: 2 * ROTATE_INTERVAL_MS,
          intervals: [2_000],
        })
        .toBeGreaterThan(left);

      await setMode(page, "off");
      // A rotation that was under way when the mode changed is over by now.
      await page.waitForTimeout(2_000);
      const shownBefore = await logLines(TO_CONSOLE_PAGE);
      const showingsBefore = await logLines(SHOWING_BEGINS);
      await page.waitForTimeout(2 * ROTATE_INTERVAL_MS + 5_000);
      expect(
        await logLines(TO_CONSOLE_PAGE),
        "rotations to the console page while it is off",
      ).toBeLessThanOrEqual(shownBefore);
      expect(
        await logLines(SHOWING_BEGINS),
        "showings of the console page while it is off",
      ).toBeLessThanOrEqual(showingsBefore);
    } finally {
      await callJsonRpc(page, "setDefaultLogLevel", { level: originalLevel }).catch(() => {});
      await restoreMode(page, original);
      await restoreDisplay();
    }
  });
});
