import { test, expect, type Page } from "@playwright/test";

import { callJsonRpc, withRpcPage } from "./helpers";

// The KVM keeps the readings of the DC power extension. These tests need a
// device whose active extension is the DC power extension and sends readings;
// without one they skip. They only read, and change nothing.
//
// The suite's global setup and teardown do change the device, whichever tests
// are selected and also when these skip: with a device shell the teardown
// deletes the configuration, and BASELINE_BINARY_PATH installs that app. On a
// device in use, run this spec with JETKVM_DEVICE_SSH=0 and without
// BASELINE_BINARY_PATH. It needs neither a shell nor that file.

const SECOND_ROWS_WAIT_MS = 5_000;
const BUCKET_MS = 10_000;
// The most rows in one answer, whatever limit is asked for.
const MAX_ROWS = 300;

interface Row {
  time: number;
  readings: number;
  isOn: boolean;
  changed: boolean;
  mV: [number, number, number];
  mA: [number, number, number];
  mW: [number, number, number];
  restoreState?: number;
}

interface History {
  active: boolean;
  clockSet: boolean;
  resolution: "1s" | "10s";
  from: number;
  to: number;
  rows: Row[];
  more: boolean;
  missed: boolean;
  cursor: string;
}

interface Query {
  since?: number;
  resolution?: "auto" | "1s" | "10s";
  limit?: number;
  cursor?: string;
}

const history = async (page: Page, query: Query = {}) =>
  (await callJsonRpc(page, "getDCPowerHistory", { ...query })) as History;

function checkPage(page: History): void {
  expect(page.active).toBe(true);
  for (const row of page.rows) {
    expect(row.readings).toBeGreaterThan(0);
    for (const [min, avg, max] of [row.mV, row.mA, row.mW]) {
      expect(min).toBeLessThanOrEqual(avg);
      expect(avg).toBeLessThanOrEqual(max);
    }
    expect(row.time).toBeGreaterThanOrEqual(page.from);
    expect(row.time).toBeLessThanOrEqual(page.to);
  }
}

/** Follow the cursor until nothing is left, or until `enough` rows. */
async function follow(page: Page, query: Query, enough = Infinity) {
  const rows: Row[] = [];
  let answer = await history(page, query);
  for (;;) {
    checkPage(answer);
    expect(answer.missed, "rows were lost between two pages").toBe(false);
    if (query.limit) expect(answer.rows.length).toBeLessThanOrEqual(query.limit);
    rows.push(...answer.rows);
    if (!answer.more || rows.length >= enough) return { rows, cursor: answer.cursor };
    expect(answer.rows.length, "a page before the last one has rows").toBeGreaterThan(0);
    answer = await history(page, { limit: query.limit, cursor: answer.cursor });
  }
}

test.describe("DC power history", () => {
  // Reads only, and says why the device cannot be used. The shared helpers
  // would set up a device that is not set up.
  test.beforeAll(async ({ browser }) => {
    const origin = new URL(process.env.JETKVM_URL!).origin;
    const status = await fetch(`${origin}/device/status`);
    if (!status.ok) throw new Error(`device status failed: ${status.status}`);
    const { isSetup } = (await status.json()) as { isSetup: boolean };
    test.skip(!isSetup, "the device is not set up");
    const probe = await fetch(`${origin}/device`);
    test.skip(probe.status === 401, "the device is password protected");

    await withRpcPage(browser, async page => {
      const extension = (await callJsonRpc(page, "getActiveExtension")) as string;
      test.skip(
        extension !== "dc-power",
        `the active extension is "${extension}", not the DC power extension`,
      );
      const before = await history(page, { resolution: "1s" }).catch((error: unknown) => {
        test.skip(/method not found/i.test(String(error)), "the device has no DC power history");
        throw error;
      });
      test.skip(!before.clockSet, "the device does not know the time");
      const { cursor } = await follow(page, { resolution: "1s" });
      await page.waitForTimeout(SECOND_ROWS_WAIT_MS);
      const after = await history(page, { cursor });
      test.skip(after.rows.length === 0, "the DC power extension sends no readings");
    });
  });

  test("new readings arrive after the cursor, each one once @dc-history", async ({ browser }) => {
    await withRpcPage(browser, async page => {
      const since = Date.now() - 60 * 60 * 1000;
      const first = await follow(page, { resolution: "1s", since });
      await page.waitForTimeout(SECOND_ROWS_WAIT_MS);
      const second = await follow(page, { cursor: first.cursor });

      // One reading a second, give or take the time of the calls.
      expect(second.rows.length).toBeGreaterThanOrEqual(3);
      expect(second.rows.length).toBeLessThanOrEqual(30);
      const times = [...first.rows, ...second.rows].map(row => row.time);
      expect(new Set(times).size, "a reading came twice").toBe(times.length);
      for (const row of second.rows) {
        expect(row.readings).toBe(1);
        expect(Math.abs(row.time - Date.now()), "the time of a new reading").toBeLessThan(120_000);
      }

      // The newest one is what the KVM shows as the present state, unless the
      // load has changed in between; the voltage hardly does.
      const state = (await callJsonRpc(page, "getDCPowerState")) as { voltage: number };
      const latest = second.rows[second.rows.length - 1];
      expect(Math.abs(latest.mV[1] / 1000 - state.voltage)).toBeLessThan(2);
    });
  });

  test("small pages give the same readings as large ones @dc-history", async ({ browser }) => {
    await withRpcPage(browser, async page => {
      const newest = await history(page, { resolution: "1s", since: Date.now() - 30_000 });
      test.skip(newest.rows.length < 5, "there are not enough readings yet");
      const since = newest.rows[0].time;

      const small = await follow(page, { resolution: "1s", since, limit: 3 });
      const large = await follow(page, { resolution: "1s", since });
      expect(large.rows.slice(0, small.rows.length)).toEqual(small.rows);
      expect(small.rows.length).toBeGreaterThanOrEqual(newest.rows.length);
    });
  });

  test("the stored buckets page without a gap in the answer @dc-history", async ({ browser }) => {
    await withRpcPage(browser, async page => {
      const large = await follow(page, { resolution: "10s", limit: 60 }, 60);
      test.skip(large.rows.length === 0, "no bucket is stored yet; the first takes 3 minutes");
      const small = await follow(
        page,
        { resolution: "10s", since: large.rows[0].time, limit: 7 },
        large.rows.length,
      );
      expect(small.rows.slice(0, large.rows.length)).toEqual(large.rows);
      for (const row of large.rows) expect(row.time % BUCKET_MS).toBe(0);
    });
  });

  test("the server keeps to the limit and refuses a wrong query @dc-history", async ({
    browser,
  }) => {
    await withRpcPage(browser, async page => {
      const two = await history(page, { resolution: "1s", limit: 2 });
      expect(two.rows.length, "rows with limit 2").toBe(2);
      expect(two.more).toBe(true);
      await expect(callJsonRpc(page, "getDCPowerHistory", { cursor: "x" })).rejects.toThrow(
        /cursor/,
      );
    });
  });

  test("the server has a cap of its own @dc-history", async ({ browser }) => {
    await withRpcPage(browser, async page => {
      const all = await follow(page, { resolution: "1s" }, MAX_ROWS + 1);
      test.skip(all.rows.length <= MAX_ROWS, "the cap shows after 5 minutes of readings");
      const capped = await history(page, { resolution: "1s", limit: 1_000_000 });
      expect(capped.rows.length).toBe(MAX_ROWS);
      expect(capped.more).toBe(true);
    });
  });
});
