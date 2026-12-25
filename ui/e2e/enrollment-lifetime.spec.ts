import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";

import { test, expect, type Page } from "@playwright/test";

import { callJsonRpc, rebootAndReconnect, waitForWebRTCReady } from "./helpers";

// An enrollment that waits for days: the code stays on the page when it is
// loaded again and, with a reboot, after the device comes back.
//
//   JETKVM_ENROLLMENT_CLOUD_HOST=ip  an address of the test runner that the
//                                    device reaches. This spec runs a test
//                                    cloud there. The cloud URL of the device
//                                    is changed and put back.
//   JETKVM_ALLOW_REBOOT=1            with it, also reboot the device (not the
//                                    connected computer).
//
// It runs only on a device without a password, and never on an adopted one or
// one that has an enrollment or a pairing pending. Run it with
// JETKVM_DEVICE_SSH=0 and without BASELINE_BINARY_PATH on a device in use.

const cloudHost = process.env.JETKVM_ENROLLMENT_CLOUD_HOST;
const userCode = "BCDF-GHJK";

interface TestCloud {
  server: Server;
  url: string;
  starts: number;
  // The secrets of the polls, in order.
  polls: string[];
  cancels: string[];
}

async function startTestCloud(host: string): Promise<TestCloud> {
  const cloud: TestCloud = { server: createServer(), url: "", starts: 0, polls: [], cancels: [] };
  cloud.server.on("request", (request, response) => {
    let text = "";
    request.on("data", chunk => (text += chunk));
    request.on("end", () => {
      const secret = () => (JSON.parse(text) as { secret: string }).secret;
      const answer = (status: number, body?: unknown) => {
        response.writeHead(status, { "Content-Type": "application/json" });
        response.end(body === undefined ? undefined : JSON.stringify(body));
      };
      switch (request.url) {
        case "/devices/enrollments":
          cloud.starts += 1;
          return answer(201, {
            userCode,
            expiresAt: new Date(Date.now() + 48 * 3600_000).toISOString(),
            interval: 5,
          });
        case "/devices/enrollments/poll":
          cloud.polls.push(secret());
          return answer(200, { status: "pending" });
        case "/devices/enrollments/cancel":
          cloud.cancels.push(secret());
          return answer(204);
        default:
          return answer(404);
      }
    });
  });
  await new Promise<void>((resolve, reject) => {
    cloud.server.once("error", reject);
    cloud.server.listen(0, resolve);
  });
  cloud.url = `http://${host}:${(cloud.server.address() as AddressInfo).port}`;
  return cloud;
}

async function expectCodeOnThePage(page: Page) {
  await page.goto("/settings/access/cloud");
  await expect(page.getByTestId("cloud-enrollment-code")).toHaveText(userCode, { timeout: 30_000 });
}

test.describe("enrollment lifetime", { tag: "@enrollment-lifetime" }, () => {
  test.skip(!cloudHost, "set JETKVM_ENROLLMENT_CLOUD_HOST to an address of this runner");

  test("a code for two days outlives the page and a reboot", async ({ page }) => {
    test.setTimeout(300_000);
    const info = (await (await page.request.get("/cloud/pairing")).json()) as {
      adopted: boolean;
      pending: boolean;
      authMode: string;
    };
    test.skip(info.adopted, "the device is adopted");
    test.skip(info.pending, "an enrollment or a pairing is pending");
    test.skip(info.authMode !== "noPassword", "needs a device that is set up without a password");

    await page.goto("/");
    await waitForWebRTCReady(page);
    const before = (await callJsonRpc(page, "getCloudState")) as { url: string; appUrl: string };
    const cloud = await startTestCloud(cloudHost!);
    try {
      await callJsonRpc(page, "setCloudUrl", { apiUrl: cloud.url, appUrl: cloud.url });
      const started = await callJsonRpc(
        page,
        "startCloudEnrollment",
        { sendScreen: false },
        30_000,
      );
      expect(started).toMatchObject({ userCode });
      expect(JSON.stringify(started)).not.toContain("secret");

      await expectCodeOnThePage(page);
      await page.reload();
      await expectCodeOnThePage(page);
      await expect.poll(() => cloud.polls.length, { timeout: 30_000 }).toBeGreaterThan(0);

      if (process.env.JETKVM_ALLOW_REBOOT === "1") {
        await rebootAndReconnect(page);
        const polled = cloud.polls.length;
        await expectCodeOnThePage(page);
        await expect.poll(() => cloud.polls.length, { timeout: 150_000 }).toBeGreaterThan(polled);
        expect(new Set(cloud.polls).size, "one secret, before and after").toBe(1);
      }
      expect(cloud.starts).toBe(1);

      await callJsonRpc(page, "cancelCloudEnrollment");
      expect(await callJsonRpc(page, "getCloudEnrollmentState")).toMatchObject({ status: "idle" });
      await expect.poll(() => cloud.cancels).toEqual([cloud.polls[0]]);
    } finally {
      const now = (await callJsonRpc(page, "getCloudState")) as { url: string };
      // Changing the cloud also ends the enrollment.
      if (now.url === cloud.url) {
        await callJsonRpc(page, "setCloudUrl", { apiUrl: before.url, appUrl: before.appUrl });
      }
      cloud.server.closeAllConnections();
      cloud.server.close();
    }
  });
});
