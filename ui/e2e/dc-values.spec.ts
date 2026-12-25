import { test, expect, type Page } from "@playwright/test";

import { CLEAR_MIN_SECONDS, notCleared } from "./dc-values-clear";
import { callJsonRpc, ensureRpcReady, withRpcPage } from "./helpers";

// The values that the DC power extension measures itself, if its firmware can.
// These tests need a device whose active extension is the DC power extension;
// without one they skip. With a firmware that reports no values they check that
// the section says so.
//
// On a device in use, run them with JETKVM_DEVICE_SSH=0 and without
// BASELINE_BINARY_PATH. With a device shell the suite's global teardown
// deletes the configuration of the device, also when every test here skips.
//
// Everything here only reads, with one exception: with
// JETKVM_DC_VALUES_CLEAR=1 the last test clears the energy counter, the
// ranges and the count of sags of the extension. That cannot be undone.
// Nothing here sends a power command.

const CLEAR = process.env.JETKVM_DC_VALUES_CLEAR === "1";
const NEEDS_FIRMWARE =
  "This extension firmware does not report these values. Update it to see them.";

interface Range {
  minVoltage: number | null;
  maxVoltage: number | null;
  maxCurrent: number | null;
  sags: number | null;
  sagNow: boolean | null;
}

interface Values extends Range {
  readAt: string | null;
  sinceStart: Range | null;
  energyWh: number | null;
  energySeconds: number | null;
  starts: number | null;
  coldStarts: number | null;
  uptimeSeconds: number | null;
  recentStarts: { number: number; kind: string; ranSeconds: number | null; at: string | null }[];
  lastInstall: { result: string; starts: number | null } | null;
}

interface State {
  support: "unknown" | "supported" | "unsupported" | "incompatible";
  values: Values | null;
}

const readState = async (page: Page) => (await callJsonRpc(page, "getDCExtensionValues")) as State;

// The extension is asked after its first reading, and an older firmware is
// known only once it has left the questions unanswered.
async function settledState(page: Page): Promise<State> {
  const deadline = Date.now() + 40_000;
  let state = await readState(page);
  while (
    (state.support === "unknown" || (state.support === "supported" && !state.values)) &&
    Date.now() < deadline
  ) {
    await page.waitForTimeout(500);
    state = await readState(page);
  }
  return state;
}

// Read-only check that the device can be used as it is: the shared helpers
// would set up a device that is not set up.
async function whyDeviceCannotBeUsed(): Promise<string | null> {
  const origin = new URL(process.env.JETKVM_URL!).origin;
  const status = await fetch(`${origin}/device/status`);
  if (!status.ok) throw new Error(`device status failed: ${status.status}`);
  const { isSetup } = (await status.json()) as { isSetup: boolean };
  if (!isSetup) return "the device is not set up";
  const probe = await fetch(`${origin}/device`);
  if (probe.status === 401) {
    return "the device is password protected, and this spec does not change the access settings";
  }
  if (!probe.ok) throw new Error(`device probe failed: ${probe.status}`);
  return null;
}

async function openExtension(page: Page) {
  await page.goto("/", { waitUntil: "networkidle" });
  await ensureRpcReady(page);
  await page.getByRole("button", { name: "Extension", exact: true }).click();
  const popover = page.getByRole("dialog", { name: "Extension", exact: true });
  await expect(popover).toBeVisible();
  return popover;
}

test.describe("DC power extension values", () => {
  test.describe.configure({ timeout: 120_000 });
  let state: State;

  test.beforeAll(async ({ browser }) => {
    const unusable = await whyDeviceCannotBeUsed();
    test.skip(unusable !== null, unusable ?? "");
    await withRpcPage(browser, async page => {
      const extension = (await callJsonRpc(page, "getActiveExtension")) as string;
      test.skip(
        extension !== "dc-power",
        `the active extension is "${extension}", not the DC power extension`,
      );
      state = await settledState(page);
      test.skip(
        state.support === "unknown",
        "the DC power extension sends no readings or has not answered",
      );
    });
  });

  test("the RPC answers with values that fit together @dc-values", async ({ page }) => {
    await ensureRpcReady(page, { navigateFirst: true });
    const { support, values } = await settledState(page);
    expect(support).toBe(state.support);
    if (support !== "supported") {
      expect(values).toBeNull();
      return;
    }

    expect(values).not.toBeNull();
    const v = values!;
    if (v.minVoltage !== null && v.maxVoltage !== null) {
      expect(v.minVoltage).toBeGreaterThanOrEqual(0);
      expect(v.maxVoltage).toBeGreaterThanOrEqual(v.minVoltage);
    }
    expect(v.energyWh).toBeGreaterThanOrEqual(0);
    expect(v.sags).toBeGreaterThanOrEqual(0);
    expect(v.starts).toBeGreaterThanOrEqual(v.coldStarts ?? 0);
    expect(v.recentStarts.length).toBeGreaterThan(0);
    const numbers = v.recentStarts.map(start => start.number);
    expect(numbers, "newest first, each once").toEqual([...new Set(numbers)].sort((a, b) => b - a));
    expect(v.recentStarts[0].at, "the time of the start that runs now").not.toBeNull();
    expect(["none", "jump", "finished", "failed"]).toContain(v.lastInstall?.result);
  });

  test("the values are read again by themselves @dc-values", async ({ page }) => {
    test.skip(state.support !== "supported", `the extension reports no values (${state.support})`);
    await ensureRpcReady(page, { navigateFirst: true });
    const before = (await settledState(page)).values!;
    await expect
      .poll(async () => (await readState(page)).values?.uptimeSeconds ?? 0, {
        message: "a later round of values",
        timeout: 30_000,
      })
      .toBeGreaterThan(before.uptimeSeconds ?? 0);
    const after = (await readState(page)).values!;
    expect(after.starts, "asking does not restart the extension").toBe(before.starts);
  });

  test("the section shows the values, or what they need @dc-values", async ({ page }) => {
    const popover = await openExtension(page);
    if (state.support === "unsupported") {
      await expect(popover.getByTestId("dc-values-none")).toHaveText(NEEDS_FIRMWARE);
      await expect(popover.getByTestId("dc-values-list")).toHaveCount(0);
      await expect(popover.getByRole("button", { name: "Clear", exact: true })).toHaveCount(0);
      return;
    }
    test.skip(state.support !== "supported", `the extension reports ${state.support}`);

    await expect(popover.getByTestId("dc-values-list")).toBeVisible();
    await expect(popover.getByTestId("dc-values-none")).toHaveCount(0);
    const voltage = /^(\d+\.\d{2}\sV|unknown)$/;
    await expect(popover.getByTestId("dc-values-min-voltage")).toHaveText(voltage);
    await expect(popover.getByTestId("dc-values-max-voltage")).toHaveText(voltage);
    await expect(popover.getByTestId("dc-values-start-min-voltage")).toHaveText(voltage);
    await expect(popover.getByTestId("dc-values-energy")).toHaveText(/^\d+\.\d+\sk?Wh$/);
    await expect(popover.getByTestId("dc-values-cold-starts")).toHaveText(/^\d+$/);
    await expect(popover.getByTestId("dc-values-starts").getByRole("listitem")).toHaveCount(
      state.values!.recentStarts.length,
    );

    await page.setViewportSize({ width: 360, height: 740 });
    const list = popover.getByTestId("dc-values-list");
    await expect(list).toBeVisible();
    const overflow = await list.evaluate(element => element.scrollWidth - element.clientWidth);
    expect(overflow, "the values fit a phone").toBeLessThanOrEqual(0);
  });

  test("Clear starts the energy and the ranges anew and keeps the starts @dc-values", async ({
    page,
  }) => {
    test.skip(!CLEAR, "JETKVM_DC_VALUES_CLEAR is not 1 (clearing cannot be undone)");
    test.skip(state.support !== "supported", `the extension reports no values (${state.support})`);
    const popover = await openExtension(page);
    await expect
      .poll(async () => (await readState(page)).values?.energySeconds ?? 0, {
        message: "an energy counter that has run long enough to tell it from a cleared one",
        timeout: 60_000,
      })
      .toBeGreaterThanOrEqual(CLEAR_MIN_SECONDS);
    const before = (await settledState(page)).values!;

    await popover.getByRole("button", { name: "Clear", exact: true }).click();
    const confirm = page.getByRole("dialog", { name: /^Clear energy/ });
    const clearedAt = Date.now();
    await confirm.getByRole("button", { name: "Clear", exact: true }).click();
    await expect(confirm).toHaveCount(0);

    // The KVM shows its own zeros at once. A round that began after that, so
    // with a later uptime, carries what the extension has.
    const shown = (await readState(page)).values?.uptimeSeconds ?? 0;
    let after = before;
    let sinceClear = 0;
    await expect
      .poll(
        async () => {
          after = (await readState(page)).values ?? before;
          sinceClear = (Date.now() - clearedAt) / 1000;
          return (after.uptimeSeconds ?? 0) > shown;
        },
        { message: "a round after the clear", timeout: 20_000 },
      )
      .toBe(true);
    expect(notCleared(before, after, sinceClear)).toEqual([]);
    // The range since the start is not touched.
    expect(after.sinceStart?.maxVoltage).toBeGreaterThanOrEqual(before.sinceStart?.maxVoltage ?? 0);
    expect(after.starts).toBe(before.starts);
    expect(after.coldStarts).toBe(before.coldStarts);
    expect(after.recentStarts.map(start => start.number)).toEqual(
      before.recentStarts.map(start => start.number),
    );
  });
});
