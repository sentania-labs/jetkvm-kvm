import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "fs";
import { tmpdir } from "os";
import { basename, join } from "path";

import { test, expect, type Locator, type Page } from "@playwright/test";

import { callJsonRpc, ensureRpcReady, withRpcPage } from "./helpers";

// The firmware of the DC power extension is updated over the serial link.
// These tests need a device whose active extension is the DC power extension
// with a firmware that takes updates this way; without one they skip.
//
// JETKVM_DC_FIRMWARE is the path of the firmware file (.upd) of the version
// the extension already runs. The tests that install or send a firmware skip
// without it. Installing the running version again leaves the extension as
// it was found.
//
// Nothing here switches the power output: the only command sent besides the
// update is the restore setting, with the value it already has.

const FIRMWARE_PATH = process.env.JETKVM_DC_FIRMWARE ?? "";
const NEEDS_FILE = "JETKVM_DC_FIRMWARE is not set (path of the .upd of the running version)";

// A transfer of about 47 KB takes about 8 s and the install about 1.5 s.
const UPDATE_TIMEOUT_MS = 90_000;
const PIECE_SIZE = 12 * 1024;

interface FirmwareUpdate {
  phase: "checking" | "sending" | "verifying" | "applying" | "done" | "failed";
  bytesSent: number;
  bytesTotal: number;
  error?: string;
  oldVersion: string;
  newVersion?: string;
}

interface FirmwareState {
  version: string;
  support: "unknown" | "supported" | "unsupported";
  maxSize: number;
  update: FirmwareUpdate | null;
}

interface PowerState {
  isOn: boolean;
  voltage: number;
  current: number;
  power: number;
  restoreState: number;
}

const firmwareState = async (page: Page) =>
  (await callJsonRpc(page, "getDCFirmwareState")) as FirmwareState;
const powerState = async (page: Page) => (await callJsonRpc(page, "getDCPowerState")) as PowerState;
const isRunning = (update: FirmwareUpdate | null) =>
  update !== null && update.phase !== "done" && update.phase !== "failed";

// CRC-32 (IEEE) as the device computes it over the file.
function crc32(bytes: Uint8Array): string {
  let crc = 0xffffffff;
  for (const byte of bytes) {
    crc ^= byte;
    for (let bit = 0; bit < 8; bit++) crc = crc & 1 ? (crc >>> 1) ^ 0xedb88320 : crc >>> 1;
  }
  return ((crc ^ 0xffffffff) >>> 0).toString(16).padStart(8, "0");
}

// The version and the capability are known once the extension has sent a
// reading and answered; right after the app or the extension starts they are
// not.
async function settledFirmwareState(page: Page, timeoutMs = 15_000): Promise<FirmwareState> {
  const deadline = Date.now() + timeoutMs;
  let state = await firmwareState(page);
  while (state.support === "unknown" && !isRunning(state.update) && Date.now() < deadline) {
    await page.waitForTimeout(500);
    state = await firmwareState(page);
  }
  return state;
}

// Read-only check that the device can be used as it is. The shared helpers
// would finish the setup of a device that is not set up, and their password
// recovery edits the configuration over a shell; this spec does neither and
// skips instead.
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

// Ends an update of this spec that is still running: cancelled, or awaited
// when the install has begun. Throws, naming what is left, when it cannot.
async function endRunningUpdate(page: Page): Promise<void> {
  const deadline = Date.now() + 60_000;
  let cancelError = "";
  for (;;) {
    const { update } = await firmwareState(page);
    if (!isRunning(update)) return;
    if (Date.now() > deadline) {
      throw new Error(
        `a firmware update of the DC power extension is left running: ${JSON.stringify(update)}${cancelError && `; cancel failed with: ${cancelError}`}`,
      );
    }
    if (update?.phase !== "applying") {
      // A cancel can lose the race with the end of the update; the loop
      // decides by the state, and reports the last error if it stays running.
      await callJsonRpc(page, "cancelDCFirmwareUpdate").catch((error: unknown) => {
        cancelError = String(error);
      });
    }
    await page.waitForTimeout(500);
  }
}

async function expectNoUpdateRunning(page: Page): Promise<void> {
  const { update } = await firmwareState(page);
  expect(isRunning(update), `an update is running: ${JSON.stringify(update)}`).toBe(false);
}

async function waitForPhase(
  page: Page,
  wanted: (update: FirmwareUpdate) => boolean,
  what: string,
  timeoutMs = UPDATE_TIMEOUT_MS,
): Promise<FirmwareUpdate> {
  const started = Date.now();
  let last: FirmwareUpdate | null = null;
  while (Date.now() - started < timeoutMs) {
    last = (await firmwareState(page)).update;
    if (last && wanted(last)) return last;
    // Until the new update exists the state still shows the result of the
    // one before, so an ended update counts only after a while.
    if (last && !isRunning(last) && Date.now() - started > 20_000) break;
    await page.waitForTimeout(50);
  }
  throw new Error(`the update never reached ${what}: ${JSON.stringify(last)}`);
}

async function openFirmwareSection(page: Page): Promise<Locator> {
  await page.goto("/", { waitUntil: "networkidle" });
  await ensureRpcReady(page);
  await page.getByRole("button", { name: "Extension", exact: true }).click();
  const popover = page.getByRole("dialog", { name: "Extension", exact: true });
  await expect(popover).toBeVisible();
  await expect(popover.getByTestId("dc-firmware-version")).toBeVisible();
  return popover;
}

// Choose a file and confirm the update. The section always asks first and
// looks at the file after the confirmation, so a wrong file gets the dialog
// too. The dialog's root element has no box of its own (its parts are
// fixed), so the form inside it is what is addressed, as in the other specs.
async function startUpdateInUi(page: Page, popover: Locator, path: string): Promise<void> {
  await popover.getByTestId("dc-firmware-file").setInputFiles(path);
  await expect(popover.getByText(basename(path), { exact: true })).toBeVisible();
  await popover.getByTestId("dc-firmware-update").click();
  const confirm = page
    .locator("form")
    .filter({ has: page.getByRole("heading", { name: /^Update the extension firmware/ }) });
  await confirm.getByRole("button", { name: "Update firmware", exact: true }).click();
  await expect(confirm).toHaveCount(0);
}

async function uploadAndStartByRpc(page: Page, file: Uint8Array): Promise<void> {
  for (let offset = 0; offset < file.length; offset += PIECE_SIZE) {
    const piece = Buffer.from(file.subarray(offset, offset + PIECE_SIZE)).toString("base64");
    await callJsonRpc(page, "uploadDCFirmwareChunk", { offset, data: piece });
  }
  await callJsonRpc(page, "startDCFirmwareUpdate", { size: file.length, crc32: crc32(file) });
}

test.describe("DC power extension firmware update", () => {
  let found: { firmware: FirmwareState; power: PowerState } | undefined;
  let scratch = "";

  // Registered before anything of this spec touches the device. An update
  // is the only thing a test starts; it is ended after each test, and a
  // failure to end it fails that test.
  test.afterEach(async ({ browser }) => {
    if (!found) return;
    await withRpcPage(browser, endRunningUpdate);
  });

  // Nothing here lasts beyond a test, so this is a check, with one repair:
  // the restore setting is put back if it differs. Whatever is not as it
  // was found fails the run and is named. The power output is reported and
  // never switched from here.
  test.afterAll(async ({ browser }) => {
    if (scratch) rmSync(scratch, { recursive: true, force: true });
    if (!found) return;
    const before = found;
    const left: string[] = [];
    await withRpcPage(browser, async page => {
      await endRunningUpdate(page).catch((error: unknown) => left.push(String(error)));
      const extension = (await callJsonRpc(page, "getActiveExtension")) as string;
      if (extension !== "dc-power") {
        left.push(`the active extension is now "${extension}", it was "dc-power"`);
        return;
      }
      const power = await powerState(page);
      if (power.isOn !== before.power.isOn) {
        left.push(`the power output is now ${power.isOn ? "on" : "off"}, not restored`);
      }
      if (power.restoreState !== before.power.restoreState) {
        const change = `the restore setting was ${before.power.restoreState} and is now ${power.restoreState}`;
        await callJsonRpc(page, "setDCRestoreState", { state: before.power.restoreState }).then(
          () => left.push(`${change}; the old value was sent again`),
          (error: unknown) => left.push(`${change}; restoring it failed: ${String(error)}`),
        );
      }
      const firmware = await settledFirmwareState(page);
      if (firmware.version !== before.firmware.version) {
        left.push(
          `the extension firmware was ${before.firmware.version} and is now ${firmware.version || "unknown"}, not restored`,
        );
      }
    });
    expect(left, "state that is not as it was found").toEqual([]);
  });

  // Reads only. The first thing that changes the device is an update that a
  // test starts, after every check here has passed.
  test.beforeAll(async ({ browser }) => {
    const unusable = await whyDeviceCannotBeUsed();
    test.skip(unusable !== null, unusable ?? "");
    await withRpcPage(browser, async page => {
      const extension = (await callJsonRpc(page, "getActiveExtension")) as string;
      test.skip(
        extension !== "dc-power",
        `the active extension is "${extension}", not the DC power extension`,
      );
      let firmware: FirmwareState;
      try {
        firmware = await settledFirmwareState(page);
      } catch (error) {
        test.skip(
          /method not found/i.test(String(error)),
          "device has no DC extension firmware update (getDCFirmwareState)",
        );
        throw error;
      }
      test.skip(
        isRunning(firmware.update),
        "a firmware update of the extension is running that this spec did not start",
      );
      test.skip(
        firmware.support !== "supported",
        firmware.support === "unsupported"
          ? `the extension firmware ${firmware.version || "(unknown version)"} cannot be updated from the KVM`
          : "the DC power extension sends no readings or has not answered",
      );
      const power = await powerState(page);
      scratch = mkdtempSync(join(tmpdir(), "jetkvm-e2e-dc-"));
      found = { firmware, power };
    });
  });

  test("the Firmware section shows the version of the extension @dc-extension", async ({
    page,
  }) => {
    const popover = await openFirmwareSection(page);
    const { version } = await settledFirmwareState(page);
    expect(version, "version as reported by the extension").toMatch(/^\d+\.\d+\.\d+/);
    await expect(popover.getByTestId("dc-firmware-version")).toHaveText(version);
    await expect(popover.getByTestId("dc-firmware-update")).toBeVisible();
    await expect(popover.getByTestId("dc-firmware-needs-usb")).toHaveCount(0);
  });

  test("installing the running version again reports it as before and keeps power and readings @dc-extension", async ({
    page,
  }) => {
    test.skip(!FIRMWARE_PATH, NEEDS_FILE);
    test.setTimeout(UPDATE_TIMEOUT_MS + 60_000);

    const popover = await openFirmwareSection(page);
    await expectNoUpdateRunning(page);
    const before = { firmware: await settledFirmwareState(page), power: await powerState(page) };
    expect(before.firmware.support).toBe("supported");

    await startUpdateInUi(page, popover, FIRMWARE_PATH);
    const progress = popover.getByRole("progressbar", { name: "Firmware update progress" });
    await expect(progress).toBeVisible({ timeout: 20_000 });
    // The result of an earlier update is gone while this one runs, so the
    // result read below belongs to this update.
    const result = popover.getByTestId("dc-firmware-result");
    await expect(result).toHaveCount(0);
    await expect(popover.getByText(/Sending the firmware: \d+ of \d+ KB/)).toBeVisible({
      timeout: 30_000,
    });

    await expect(result).toBeVisible({ timeout: UPDATE_TIMEOUT_MS });
    await expect(result).toHaveText(
      `Firmware installed. Version ${before.firmware.version}, as before.`,
    );
    await expect(progress).toHaveCount(0);

    const { update } = await firmwareState(page);
    expect(update).toMatchObject({
      phase: "done",
      oldVersion: before.firmware.version,
      newVersion: before.firmware.version,
      bytesTotal: readFileSync(FIRMWARE_PATH).length,
    });
    expect(update?.bytesSent).toBe(update?.bytesTotal);

    // The version and the capability are asked again after an update, and
    // only once a reading has arrived: "supported" means the new firmware
    // sends readings and answers.
    await expect
      .poll(async () => (await firmwareState(page)).support, {
        message: "the extension reports readings and its version after the install",
        timeout: 20_000,
      })
      .toBe("supported");
    expect((await firmwareState(page)).version).toBe(before.firmware.version);
    await expect(popover.getByTestId("dc-firmware-version")).toHaveText(before.firmware.version);

    const after = await powerState(page);
    expect(after.isOn, "power output after the install").toBe(before.power.isOn);
    expect(after.restoreState, "restore setting after the install").toBe(before.power.restoreState);
    expect(Number.isFinite(after.voltage) && after.voltage >= 0, "voltage reading").toBe(true);
  });

  test("a file that is not a firmware is refused in the browser @dc-extension", async ({
    page,
  }) => {
    const notFirmware = join(scratch, "not-a-firmware.upd");
    writeFileSync(notFirmware, Buffer.alloc(2048, 0x55));

    const popover = await openFirmwareSection(page);
    await expectNoUpdateRunning(page);
    const before = await firmwareState(page);

    await startUpdateInUi(page, popover, notFirmware);
    await expect(popover.getByText("Not a firmware file for this extension.")).toBeVisible();
    await expect(popover.getByRole("progressbar")).toHaveCount(0);
    // No update was started, so nothing went to the extension.
    expect((await firmwareState(page)).update).toEqual(before.update);
  });

  test("a firmware file with a wrong checksum is refused by the KVM before the transfer @dc-extension", async ({
    page,
  }) => {
    // A correct header (magic, format version 1, payload size) with a CRC
    // that does not match the payload.
    const payload = Buffer.alloc(1024, 0xa5);
    const header = Buffer.alloc(16);
    header.write("JKDC", 0, "latin1");
    header.writeUInt32LE(1, 4);
    header.writeUInt32LE(payload.length, 8);
    header.writeUInt32LE(0x12345678, 12);
    const damaged = join(scratch, "wrong-checksum.upd");
    writeFileSync(damaged, Buffer.concat([header, payload]));

    const popover = await openFirmwareSection(page);
    await expectNoUpdateRunning(page);
    const before = await firmwareState(page);

    await startUpdateInUi(page, popover, damaged);
    await expect(popover.getByText(/Update not started: .*checksum mismatch/)).toBeVisible({
      timeout: 20_000,
    });
    // The check runs before the update exists: no phase was entered, so no
    // command of the update was written to the extension.
    const after = await firmwareState(page);
    expect(after.update).toEqual(before.update);
    expect(after.version).toBe(before.version);
  });

  test("cancelling during the transfer ends the update, and another one can start @dc-extension", async ({
    page,
  }) => {
    test.skip(!FIRMWARE_PATH, NEEDS_FILE);
    test.setTimeout(UPDATE_TIMEOUT_MS + 60_000);

    const popover = await openFirmwareSection(page);
    await expectNoUpdateRunning(page);
    const before = { firmware: await settledFirmwareState(page), power: await powerState(page) };
    const progress = popover.getByRole("progressbar", { name: "Firmware update progress" });
    const cancelInSection = popover
      .getByTestId("dc-firmware-progress")
      .getByRole("button", { name: "Cancel", exact: true });

    for (const round of ["first", "second"]) {
      await startUpdateInUi(page, popover, FIRMWARE_PATH);
      await waitForPhase(
        page,
        update => update.phase === "sending" && update.bytesSent > 0,
        `the transfer (${round} update)`,
      );
      await expect(progress).toBeVisible();
      // The result of the update before is gone while this one runs.
      const result = popover.getByTestId("dc-firmware-result");
      await expect(result).toHaveCount(0);
      await cancelInSection.click();

      await expect(result).toBeVisible({ timeout: 20_000 });
      await expect(result).toContainText("Firmware update failed: the update was cancelled");
      await expect(progress).toHaveCount(0);

      const { update } = await firmwareState(page);
      expect(update?.phase, `${round} update after Cancel`).toBe("failed");
      expect(update?.bytesSent, "the transfer stopped early").toBeLessThan(update?.bytesTotal ?? 0);
      // The section offers a new update again. That the second one reaches
      // the transfer shows the extension went back to idle.
      await expect(popover.getByTestId("dc-firmware-update")).toBeVisible();
    }

    const after = await settledFirmwareState(page);
    expect(after.version, "the extension keeps its firmware").toBe(before.firmware.version);
    expect(after.support).toBe("supported");
    expect((await powerState(page)).isOn, "power output").toBe(before.power.isOn);
  });

  // The command used here is the restore setting with the value it already
  // has. It goes through the same gate as Power On and Power Off and does not
  // drive the output, so the test cannot switch the host, also when the
  // command reaches the extension.
  test("a command to the extension works during the transfer and is refused during the install @dc-extension", async ({
    page,
  }) => {
    test.skip(!FIRMWARE_PATH, NEEDS_FILE);
    test.setTimeout(UPDATE_TIMEOUT_MS + 60_000);

    await ensureRpcReady(page, { navigateFirst: true });
    await expectNoUpdateRunning(page);
    const before = { firmware: await settledFirmwareState(page), power: await powerState(page) };
    test.skip(
      ![0, 1, 2].includes(before.power.restoreState),
      `the extension reports no restore setting (${before.power.restoreState})`,
    );
    const sameSetting = () =>
      callJsonRpc(page, "setDCRestoreState", { state: before.power.restoreState });

    await uploadAndStartByRpc(page, readFileSync(FIRMWARE_PATH));

    // One command only: the extension drops a command that arrives before
    // the previous one was run, and each drop costs the transfer a retry.
    await waitForPhase(
      page,
      update => update.phase === "sending" && update.bytesSent > 0,
      "the transfer",
    );
    await sameSetting();
    expect((await firmwareState(page)).update?.phase, "still transferring").not.toBe("failed");

    await waitForPhase(page, update => update.phase === "applying", "the install");
    const refusal = await sameSetting().then(
      () => null,
      (error: unknown) => String(error),
    );
    if (refusal === null) {
      const { update } = await firmwareState(page);
      expect(
        update?.phase,
        "the command was accepted while the firmware was being installed",
      ).not.toBe("applying");
      throw new Error(
        "the install ended before the command reached the KVM, so the refusal was not observed; run the test again",
      );
    }
    expect(refusal).toContain("installing a firmware update");

    const done = await waitForPhase(page, update => update.phase === "done", "the result");
    expect(done.newVersion).toBe(before.firmware.version);
    await expect
      .poll(async () => (await firmwareState(page)).support, { timeout: 20_000 })
      .toBe("supported");
    await sameSetting();
    const after = await powerState(page);
    expect(after.isOn, "power output").toBe(before.power.isOn);
    expect(after.restoreState, "restore setting").toBe(before.power.restoreState);
  });
});
