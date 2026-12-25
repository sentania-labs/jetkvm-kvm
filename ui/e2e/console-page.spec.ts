import { test, expect, type Page } from "@playwright/test";

import {
  callJsonRpc,
  ensureRpcReady,
  getDeviceHost,
  loginLocal,
  openSelect,
  rawJsonRpc,
  rpcAvailable,
  selectOption,
  waitForDecodedFrames,
  waitForDeviceDown,
  waitForDeviceReady,
  waitForLocalAuthPage,
  waitForVideoStream,
  waitForWebRTCReady,
} from "./helpers";

// The console page of the built-in display: a still of the connected
// computer's screen. The setting has three modes. getDisplayScreen tells
// which page the display shows.
//
// The spec does not change how the device is protected and uses no shell on
// it: it signs in with JETKVM_PASSWORD when the device has a password, and
// skips when that does not open it. Each test puts back what it changed, and
// fails when it could not.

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

const CONSOLE_SCREEN = "console_screen";
const HOME_SCREEN = "home_screen";

// In rotate mode a page is up for ROTATE_INTERVAL_MS. The test asks for the
// screen every 250 ms and each answer takes a moment, so a page may be seen
// up to this much shorter or longer.
const ROTATE_TOLERANCE_MS = 3_000;

function message(error: unknown): string {
  return error instanceof Error ? error.message.split("\n")[0] : String(error);
}

let passwordRefused: string | null = null;

// Opens the device as it is. Returns why the spec cannot use it, or null.
async function signIn(page: Page): Promise<string | null> {
  await page.goto("/");
  await waitForLocalAuthPage(page);
  if (page.url().includes("/welcome")) return "the device is not set up";
  if (!page.url().includes("/login")) return null;
  const password = process.env.JETKVM_PASSWORD;
  if (!password) return "the device has a password and JETKVM_PASSWORD is not set";
  // A password that was refused is not tried again: the device locks the
  // login after some wrong ones.
  if (passwordRefused !== null) return passwordRefused;
  const { success, error } = await loginLocal(page, password, false);
  if (success) return null;
  passwordRefused = `JETKVM_PASSWORD does not open the device (${error ?? "refused"})`;
  return passwordRefused;
}

// Nothing on the device is changed before this returns: it only signs in and
// asks what the firmware can do.
async function start(page: Page, ...alsoNeeds: string[]) {
  const unusable = await signIn(page);
  test.skip(unusable !== null, `${unusable}; this spec does not change the protection`);
  await ensureRpcReady(page);
  for (const method of ["getConsolePage", ...alsoNeeds]) {
    test.skip(!(await rpcAvailable(page, method)), `device has no ${method}`);
  }
}

// Connects again after the device or the connection went away.
async function reconnect(page: Page) {
  if (
    await rawJsonRpc(page, "getDeviceID", {}, 5_000).then(
      () => true,
      () => false,
    )
  )
    return;
  await waitForDeviceReady(getDeviceHost(), 120_000);
  const unusable = await signIn(page);
  if (unusable !== null) throw new Error(unusable);
  await ensureRpcReady(page, { timeoutMs: 60_000 });
}

// What a test changed on the device, and how to put each back.
class Changes {
  private steps: { what: string; putBack: () => Promise<void> }[] = [];

  private page: Page;

  constructor(page: Page) {
    this.page = page;
  }

  // Remembers the value of a setting. Call it before the setting is changed.
  async keep(what: string, getter: string, setter: string) {
    const original = await callJsonRpc(this.page, getter);
    this.steps.unshift({
      what,
      putBack: async () => {
        await callJsonRpc(this.page, setter, { params: original });
        expect(await callJsonRpc(this.page, getter), `${what} after it was put back`).toEqual(
          original,
        );
      },
    });
    return original;
  }

  // Puts everything back, the last change first. Returns what is still
  // changed, with the reason.
  async putBack(): Promise<string[]> {
    const left: string[] = [];
    for (const { what, putBack } of this.steps) {
      try {
        await reconnect(this.page);
        await putBack();
      } catch (error) {
        left.push(`${what} (${message(error)})`);
      }
    }
    return left;
  }
}

// Runs a test that changes the device. What it changed is put back whether
// it passed or not, and a setting that could not be put back fails the test.
async function changing(page: Page, body: (changes: Changes) => Promise<void>) {
  const changes = new Changes(page);
  let failure: unknown;
  try {
    await body(changes);
  } catch (error) {
    failure = error;
  }
  const left = await changes.putBack();
  if (left.length > 0) {
    const before =
      failure === undefined ? "" : `\nBefore that the test failed: ${message(failure)}`;
    throw new Error(`The device is left changed: ${left.join("; ")}${before}`, { cause: failure });
  }
  if (failure !== undefined) throw failure;
}

const keepMode = (changes: Changes) =>
  changes.keep("the console page mode", "getConsolePage", "setConsolePage");

async function getMode(page: Page): Promise<Mode> {
  return ((await callJsonRpc(page, "getConsolePage")) as { mode: Mode }).mode;
}

async function setMode(page: Page, mode: string) {
  await callJsonRpc(page, "setConsolePage", { params: { mode } });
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
// display lit for the test.
async function keepDisplayLit(page: Page, changes: Changes) {
  const schedule = (await changes.keep(
    "the display schedule",
    "getDisplaySchedule",
    "setDisplaySchedule",
  )) as { dim: { enabled: boolean }; off: { enabled: boolean } };
  const backlight = (await changes.keep(
    "the backlight settings",
    "getBacklightSettings",
    "setBacklightSettings",
  )) as { max_brightness: number };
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
}

async function displayScreen(page: Page): Promise<string> {
  return ((await callJsonRpc(page, "getDisplayScreen")) as { screen: string }).screen;
}

// Waits until the display shows the screen and returns when it was seen.
async function screenSeen(page: Page, screen: string, timeout: number, why: string) {
  await expect
    .poll(() => displayScreen(page), { message: why, timeout, intervals: [250] })
    .toBe(screen);
  return Date.now();
}

// The page must start from the home page: the rotation waits while another
// screen is up.
async function startOnHomePage(page: Page) {
  await setMode(page, "off");
  await screenSeen(page, HOME_SCREEN, 10_000, "the display must be on its home page for this test");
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
    test.setTimeout(120_000);
    await start(page);

    await changing(page, async changes => {
      await keepMode(changes);
      await setMode(page, "off");
      let { row, select } = await openHardwareSettings(page);
      await expect(select).toHaveAttribute("data-value", "off");
      await expect(row).toContainText(MODES[0].help);

      const list = await openSelect(select);
      await expect(list.locator('[role="option"]')).toHaveText(MODES.map(({ label }) => label));
      await page.keyboard.press("Escape");

      const saved = page.getByText("Console page updated successfully");
      for (const { mode, help } of [MODES[1], MODES[2]]) {
        // The message of an earlier save is gone, so the one that comes is
        // of this save.
        await expect(saved, "no message before the save").toHaveCount(0, { timeout: 10_000 });
        await selectOption(select, mode);
        await expect(saved, `the message for ${mode}`).toBeVisible();
        await expect(select).toHaveAttribute("data-value", mode);
        await expect(row).toContainText(help);
        expect(await getMode(page), `the device saved ${mode}`).toBe(mode);
      }

      ({ row, select } = await openHardwareSettings(page));
      await expect(select, "the mode after a reload").toHaveAttribute("data-value", "rotate");
      await expect(row).toContainText(MODES[2].help);

      await selectOption(select, "off");
      await expect(select).toHaveAttribute("data-value", "off");
      await expect.poll(() => getMode(page), { message: "the device saved off" }).toBe("off");
    });
  });

  test("a mode that does not exist is refused", async ({ page }) => {
    await start(page);

    await changing(page, async changes => {
      await keepMode(changes);
      await setMode(page, "swipe");
      for (const mode of ["sideways", "", "Rotate"]) {
        await expect(setMode(page, mode), `mode ${JSON.stringify(mode)}`).rejects.toThrow(
          /console page mode must be/,
        );
      }
      expect(await getMode(page), "the mode after the refused ones").toBe("swipe");
    });
  });

  test("the setting survives a reboot", async ({ page }) => {
    test.setTimeout(360_000);
    await start(page);

    await changing(page, async changes => {
      const original = (await keepMode(changes)) as { mode: Mode };
      const mode: Mode = original.mode === "swipe" ? "rotate" : "swipe";
      await setMode(page, mode);

      await Promise.all([
        rawJsonRpc(page, "reboot", { force: true }, 5_000).catch(() => {
          // The reply can be lost in the reset; the device going down proves it.
        }),
        waitForDeviceDown(page, "the device must go down after the reboot request", 30_000),
      ]);
      await reconnect(page);
      expect(await getMode(page), "the mode after the reboot").toBe(mode);
    });
  });

  test("a viewer's video keeps playing while the console page is up", async ({ page }) => {
    test.setTimeout(180_000);
    await start(page, "getDisplayScreen");

    await changing(page, async changes => {
      await keepMode(changes);
      await keepDisplayLit(page, changes);
      await startOnHomePage(page);
      await waitForVideoStream(page);
      await waitForDecodedFrames(page);

      for (const { mode } of [MODES[2], MODES[1], MODES[0], MODES[2]]) {
        await setMode(page, mode);
        await waitForDecodedFrames(page, 5_000);
      }

      // Rotate is set. The page comes up and takes its still from the video
      // that this viewer watches. The browser decodes new frames in every
      // 2.5 s, and at least once the page is up at both ends of such a time:
      // the video played while the page was shown.
      let before = { screen: await displayScreen(page), frames: await framesDecoded(page) };
      let playedUnderThePage = false;
      let pageGone = false;
      const until = Date.now() + 4 * ROTATE_INTERVAL_MS;
      while (Date.now() < until && !(playedUnderThePage && pageGone)) {
        await page.waitForTimeout(2_500);
        const now = { screen: await displayScreen(page), frames: await framesDecoded(page) };
        expect(now.frames, `frames decoded in 2.5 s (display: ${now.screen})`).toBeGreaterThan(
          before.frames,
        );
        if (before.screen === CONSOLE_SCREEN && now.screen === CONSOLE_SCREEN)
          playedUnderThePage = true;
        if (playedUnderThePage && now.screen !== CONSOLE_SCREEN) pageGone = true;
        before = now;
      }
      expect(playedUnderThePage, "the console page was up while the video played").toBe(true);
      expect(pageGone, "the console page went away again").toBe(true);
      expect(
        await page.evaluate(() => window.__kvmTestHooks?.isVideoStreamActive()),
        "the video stream after the console page",
      ).toBe(true);
    });
  });

  test("rotate shows each page for the interval, off takes the console page away", async ({
    page,
  }) => {
    test.setTimeout(240_000);
    await start(page, "getDisplayScreen");

    await changing(page, async changes => {
      await keepMode(changes);
      await keepDisplayLit(page, changes);
      await startOnHomePage(page);

      // The home page is up for a whole interval before the first rotation,
      // counted from when the display last started the interval, so the
      // first one is not timed.
      await setMode(page, "rotate");
      const within = ROTATE_INTERVAL_MS + 2 * ROTATE_TOLERANCE_MS;
      const shown = await screenSeen(
        page,
        CONSOLE_SCREEN,
        2 * ROTATE_INTERVAL_MS + ROTATE_TOLERANCE_MS,
        "rotate shows the console page",
      );
      const left = await screenSeen(page, HOME_SCREEN, within, "rotate goes back to the home page");
      const shownAgain = await screenSeen(
        page,
        CONSOLE_SCREEN,
        within,
        "rotate shows the console page again",
      );
      for (const [what, dwell] of [
        ["the console page", left - shown],
        ["the home page", shownAgain - left],
      ] as const) {
        expect(dwell, `how long ${what} was up, in ms`).toBeGreaterThanOrEqual(
          ROTATE_INTERVAL_MS - ROTATE_TOLERANCE_MS,
        );
        expect(dwell, `how long ${what} was up, in ms`).toBeLessThanOrEqual(
          ROTATE_INTERVAL_MS + ROTATE_TOLERANCE_MS,
        );
      }

      // Off takes the page away when it is up, and never shows it.
      await setMode(page, "off");
      await screenSeen(page, HOME_SCREEN, 5_000, "off takes the console page away");
      const until = Date.now() + 2 * ROTATE_INTERVAL_MS + 5_000;
      while (Date.now() < until) {
        expect(await displayScreen(page), "the screen while the page is off").not.toBe(
          CONSOLE_SCREEN,
        );
        await page.waitForTimeout(1_000);
      }
    });
  });
});
