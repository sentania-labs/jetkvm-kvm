import { execFileSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:https";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { test, expect, type APIRequestContext, type Page } from "@playwright/test";

import { callJsonRpc, waitForWebRTCReady } from "./helpers";
import { pairingCleanup, TEST_CA_NAME, type DeviceNow, type OwnPairing } from "./pairing-cleanup";

// A cloud pairs the device by its address (GET and POST /cloud/pairing...).
//
// By default the spec only reads GET /cloud/pairing. The other cases put a
// code on the display or change the cloud of the device:
//
//   JETKVM_ALLOW_PAIRING=1        start a pairing, try wrong codes and a cloud
//                                 that is not there. The config stays as it is.
//   JETKVM_PAIRING_CLOUD_HOST=ip  with it, also complete a pairing with a test
//                                 cloud that this spec runs at that address of
//                                 the test runner. Needs openssl. The cloud
//                                 URL and the extra CA are put back.
//
// They run only on a device without a password, and never on an adopted one.
// The device takes one start in 30 seconds and ten in an hour. The spec undoes
// only what it did itself (pairing-cleanup.ts).
//
// On a device that is in use, run it with JETKVM_DEVICE_SSH=0 and without
// BASELINE_BINARY_PATH. The setup and teardown of the whole suite, not this
// spec, reset the config of a device: the teardown when it has a shell, the
// setup when BASELINE_BINARY_PATH is set. They do so for the reading case too.

const allowed = process.env.JETKVM_ALLOW_PAIRING === "1";
const cloudHost = process.env.JETKVM_PAIRING_CLOUD_HOST;

interface PairingInfo {
  supported: boolean;
  authMode: string;
  adopted: boolean;
  pending: boolean;
}

interface PairingState {
  status: string;
  code?: string;
  askedBy?: string;
}

async function pairingInfo(request: APIRequestContext): Promise<PairingInfo> {
  const response = await request.get("/cloud/pairing");
  expect(response.status()).toBe(200);
  return (await response.json()) as PairingInfo;
}

async function complete(request: APIRequestContext, fields: Record<string, unknown>) {
  const data = { pairingNonce: randomBytes(32).toString("hex"), ...fields };
  const response = await request.post("/cloud/pairing/complete", { data, timeout: 30_000 });
  return { status: response.status(), body: (await response.json()) as Record<string, string> };
}

async function startPairing(page: Page, own: OwnPairing) {
  let response = await page.request.post("/cloud/pairing/start", { data: {} });
  if (response.status() === 429) {
    const wait = Number(response.headers()["retry-after"]);
    test.skip(wait > 40, `the device takes the next pairing in ${wait} s`);
    await page.waitForTimeout(wait * 1000);
    response = await page.request.post("/cloud/pairing/start", { data: {} });
  }
  expect(response.status()).toBe(201);
  const started = (await response.json()) as { pairingId: string; expiresAt: string };
  expect(Object.keys(started).sort()).toEqual(["expiresAt", "pairingId"]);
  const state = (await callJsonRpc(page, "getCloudPairingState")) as PairingState;
  expect(state.status).toBe("pending");
  expect(state.code).toMatch(/^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$/);
  own.code = state.code;
  expect(state.askedBy).toBeTruthy();
  return { pairingId: started.pairingId, code: state.code! };
}

async function cleanUp(page: Page, own: OwnPairing) {
  const now: DeviceNow = {
    pairing: (await callJsonRpc(page, "getCloudPairingState")) as DeviceNow["pairing"],
    enrollment: (await callJsonRpc(page, "getCloudEnrollmentState")) as DeviceNow["enrollment"],
    cloud: (await callJsonRpc(page, "getCloudState")) as DeviceNow["cloud"],
    extraCA: (await callJsonRpc(page, "getExtraCA")) as DeviceNow["extraCA"],
  };
  for (const { method, params } of pairingCleanup(own, now)) {
    await callJsonRpc(page, method, params);
  }
}

function startTestCloud(host: string, dir: string): Promise<{ server: Server; ca: string }> {
  const file = (name: string) => join(dir, name);
  const openssl = (...args: string[]) => execFileSync("openssl", args, { stdio: "ignore" });
  const key = ["-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes"];
  writeFileSync(
    file("ca.cnf"),
    "[req]\ndistinguished_name=dn\nx509_extensions=ca\nprompt=no\n[dn]\n" +
      `CN=${TEST_CA_NAME}\n` +
      "[ca]\nbasicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign\n",
  );
  writeFileSync(
    file("leaf.ext"),
    `basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectAltName=IP:${host}\n`,
  );
  openssl(
    ...["req", "-x509", ...key, "-days", "2", "-config", file("ca.cnf")],
    ...["-keyout", file("ca.key"), "-out", file("ca.pem")],
  );
  openssl(
    ...["req", ...key, "-subj", "/CN=test cloud"],
    ...["-keyout", file("leaf.key"), "-out", file("leaf.csr")],
  );
  openssl(
    ...["x509", "-req", "-days", "2", "-in", file("leaf.csr"), "-extfile", file("leaf.ext")],
    ...["-CA", file("ca.pem"), "-CAkey", file("ca.key"), "-CAcreateserial"],
    ...["-out", file("leaf.pem")],
  );
  const server = createServer(
    { key: readFileSync(file("leaf.key")), cert: readFileSync(file("leaf.pem")) },
    (request, response) => {
      request.resume();
      const answer = (status: number, body?: unknown) => {
        response.writeHead(status, { "Content-Type": "application/json" });
        response.end(body === undefined ? undefined : JSON.stringify(body));
      };
      switch (request.url) {
        case "/devices/enrollments":
          return answer(201, {
            userCode: "BCDF-GHJK",
            expiresAt: new Date(Date.now() + 10 * 60_000).toISOString(),
            interval: 5,
          });
        case "/devices/enrollments/poll":
          return answer(200, { status: "pending" });
        case "/devices/enrollments/cancel":
          return answer(204);
        default:
          return answer(404);
      }
    },
  );
  const ca = readFileSync(file("ca.pem"), "utf8");
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, () => resolve({ server, ca }));
  });
}

test.describe("enrollment by address", { tag: "@enrollment-by-address" }, () => {
  test("the device tells how it can be paired, and nothing else", async ({ request }) => {
    const info = await pairingInfo(request);
    expect(Object.keys(info).sort()).toEqual(["adopted", "authMode", "pending", "supported"]);
    expect(info.supported).toBe(true);
    expect(["", "noPassword", "password"]).toContain(info.authMode);
  });

  test("only a device that was never set up gives the setup page the code", async ({ request }) => {
    const { authMode } = await pairingInfo(request);
    const response = await request.get("/cloud/pairing/local");
    expect(response.status()).toBe(authMode === "" ? 200 : 404);
    if (authMode === "") {
      const state = (await response.json()) as PairingState;
      expect(["idle", "pending"]).toContain(state.status);
    }
  });

  test.describe("on a device that may be paired", () => {
    test.skip(!allowed, "starts a pairing: set JETKVM_ALLOW_PAIRING=1 to run it");

    test.beforeEach(async ({ page }) => {
      const info = await pairingInfo(page.request);
      test.skip(info.adopted, "the device is adopted");
      test.skip(info.pending, "an enrollment or a pairing is pending");
      test.skip(info.authMode !== "noPassword", "needs a device that is set up without a password");
      await page.goto("/");
      await waitForWebRTCReady(page);
    });

    test("wrong codes end the pairing and change nothing", async ({ page }) => {
      test.setTimeout(120_000);
      const cloud = (await callJsonRpc(page, "getCloudState")) as OwnPairing["before"];
      const own: OwnPairing = { before: cloud };
      try {
        const { pairingId, code } = await startPairing(page, own);
        const target = {
          pairingId,
          cloudApiUrl: "https://127.0.0.1:9",
          cloudAppUrl: "https://127.0.0.1:9",
          sendScreen: false,
        };
        const second = await page.request.post("/cloud/pairing/start", { data: {} });
        expect(second.status()).toBe(409);

        const unreachable = await complete(page.request, { ...target, code });
        expect(unreachable).toMatchObject({ status: 502, body: { error: "cloud_unreachable" } });

        const wrong = code === "BBBB-BBBB" ? "CCCC-CCCC" : "BBBB-BBBB";
        for (let i = 0; i < 5; i++) {
          const refused = await complete(page.request, { ...target, code: wrong });
          expect(refused).toEqual({ status: 403, body: { error: "wrong_proof" } });
        }
        expect((await complete(page.request, { ...target, code })).status).toBe(403);
        expect((await pairingInfo(page.request)).pending).toBe(false);
        expect(await callJsonRpc(page, "getCloudState")).toEqual(cloud);
      } finally {
        await cleanUp(page, own);
      }
    });

    test("the code pairs the device with a test cloud", async ({ page }) => {
      test.skip(!cloudHost, "set JETKVM_PAIRING_CLOUD_HOST to an address of this runner");
      test.setTimeout(120_000);
      const extraCA = (await callJsonRpc(page, "getExtraCA")) as { status: string };
      test.skip(
        extraCA.status !== "absent",
        "the device has an extra CA, which cannot be put back",
      );
      const before = (await callJsonRpc(page, "getCloudState")) as OwnPairing["before"];
      const own: OwnPairing = { before };

      const dir = mkdtempSync(join(tmpdir(), "jetkvm-pairing-"));
      let server: Server | undefined;
      try {
        const cloud = await startTestCloud(cloudHost!, dir);
        server = cloud.server;
        const url = `https://${cloudHost}:${(server.address() as AddressInfo).port}`;
        const proof = await startPairing(page, own);
        const target = { ...proof, cloudApiUrl: url, cloudAppUrl: url };

        const untrusted = await complete(page.request, target);
        expect(untrusted).toMatchObject({ status: 502, body: { error: "cloud_tls" } });
        expect(await callJsonRpc(page, "getCloudState")).toEqual(before);

        own.cloudUrl = url;
        const paired = await complete(page.request, { ...target, extraCaPem: cloud.ca });
        expect(paired.status, JSON.stringify(paired.body)).toBe(200);
        expect(paired.body.userCode).toBe("BCDF-GHJK");
        expect(paired.body.deviceId).toBe(await callJsonRpc(page, "getDeviceID"));
        expect(await callJsonRpc(page, "getCloudState")).toMatchObject({ url, appUrl: url });
        expect(await callJsonRpc(page, "getCloudEnrollmentState")).toMatchObject({
          status: "pending",
          byPairing: true,
        });
      } finally {
        await cleanUp(page, own);
        server?.closeAllConnections();
        server?.close();
        rmSync(dir, { recursive: true, force: true });
      }
    });
  });
});
