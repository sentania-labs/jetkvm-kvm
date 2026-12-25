import assert from "node:assert/strict";
import { statSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { chromium } from "playwright";
import { rolldown } from "rolldown";

const src = fileURLToPath(new URL("../src/", import.meta.url));
const entry = fileURLToPath(new URL("./cloud-pairing-entry.ts", import.meta.url));
const aliases = { "@components/": "components/", "@hooks/": "hooks/", "@/": "" };
const mocks = {
  "@hooks/stores": "\0stores",
  "@localizations/messages.js": "\0messages",
  "@/notifications": "\0notifications",
  "@routes/devices.$id.settings.access.local-auth": "\0local-auth",
  "@/utils": "\0utils",
  "@components/FlowPage": "\0flow",
  "@components/FeatureTiles": "\0tiles",
  "@components/ThemeSwitch": "\0theme",
  "@components/ExtraCaSection": "\0extra-ca",
  "@/main": "\0main",
  "./adopt": "\0adopt",
};

const bundle = await rolldown({
  input: entry,
  checks: { moduleLevelDirective: false },
  transform: {
    define: {
      "process.env.NODE_ENV": '"production"',
      "import.meta.env": '{ "MODE": "device-test" }',
      "import.meta.hot": "undefined",
    },
  },
  plugins: [
    {
      name: "cloud-pairing-test-env",
      resolveId(source) {
        if (source === entry) return entry;
        if (mocks[source]) return mocks[source];
        const prefix = Object.keys(aliases).find(alias => source.startsWith(alias));
        if (!prefix) return;
        const base = `${src}${aliases[prefix]}${source.slice(prefix.length)}`;
        return ["", ".tsx", ".ts"]
          .map(ext => base + ext)
          .find(path => statSync(path, { throwIfNoEntry: false })?.isFile());
      },
      load(id) {
        if (id === "\0stores")
          return `
        export const useRTCStore = () => ({ rpcDataChannel: window.channel });
        export const useFailsafeModeStore = () => ({ isFailsafeMode: false, reason: "" });
      `;
        if (id === "\0messages")
          return `export const m = new Proxy({}, { get: (_, name) => params =>
            [name, ...Object.values(params ?? {})].join(" ") });`;
        if (id === "\0local-auth")
          return "export const MIN_PASSWORD_LENGTH = 8, MAX_PASSWORD_LENGTH = 72;";
        if (id === "\0utils")
          return "export const cloudAdoptUrl = () => ''; export const isMac = false;";
        if (id === "\0flow") return "export const FlowPage = ({ children }) => children;";
        if (id === "\0tiles") return "export const FeatureTiles = () => null;";
        if (id === "\0extra-ca") return "export const ExtraCaSection = () => null;";
        if (id === "\0main") return "export const isOnDevice = true;";
        if (id === "\0adopt") return "export {};";
        if (id === "\0theme") return "export const ThemeSwitch = () => null;";
        if (id === "\0notifications")
          return "export default { error: text => window.notified.push(text) };";
        if (id === entry)
          return `
        import { createElement } from "react";
        import { createRoot } from "react-dom/client";
        import { flushSync } from "react-dom";
        import { createMemoryRouter, RouterProvider } from "react-router";
        import { CloudPairing, SetupCloudPairing } from "../src/components/CloudPairing";
        import { CloudEnrollment } from "../src/components/CloudEnrollment";
        import Settings from "../src/routes/devices.$id.settings.access.cloud";
        import WelcomeRoute, { WelcomePasswordRoute } from "../src/routes/welcome-local";
        const views = {
          route: () => createElement(Settings, { Pairing: CloudPairing }),
          settings: () => createElement(CloudPairing, {
            onEnded: () => window.ended++,
          }),
          setup: () => createElement(SetupCloudPairing, { onEnded: () => window.ended++ }),
          enrollment: () => createElement(CloudEnrollment, {
            cloudApiUrl: "https://api.page.test",
            cloudAppUrl: "https://page.test",
            savedApiUrl: "https://api.paired.test",
            savedAppUrl: "https://paired.test",
            onApproved: () => {},
          }),
        };
        let root = null;
        window.mount = view => {
          root?.unmount();
          root = createRoot(document.getElementById("root"));
          const status = async () => ({ isSetup: window.isSetup, sku: "jetkvm" });
          const routes = view === "welcome" || view === "welcome/password"
            ? [
                { path: "/welcome", element: createElement(WelcomeRoute), loader: status },
                { path: "/welcome/password", element: createElement(WelcomePasswordRoute), loader: status },
              ]
            : [{ path: "*", element: views[view]() }];
          const router = createMemoryRouter(routes, { initialEntries: ["/" + view] });
          flushSync(() => root.render(createElement(RouterProvider, { router })));
        };
      `;
      },
    },
  ],
});
const { output } = await bundle.generate({ format: "iife" });
await bundle.close();

const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true });
try {
  const page = await browser.newPage();
  const errors = [];
  page.on("pageerror", error => errors.push(error.message));
  await page.clock.install();
  await page.setContent('<div id="root"></div>');
  await page.addScriptTag({ content: output[0].code });

  // The device answers getCloudPairingState from window.state.
  async function mount(state, { supported = true } = {}) {
    await page.evaluate(
      ({ state, supported }) => {
        window.calls = [];
        window.notified = [];
        window.ended = 0;
        window.state = state;
        window.channel = Object.assign(new EventTarget(), {
          readyState: "open",
          send(data) {
            const { id, method } = JSON.parse(data);
            window.calls.push(method);
            if (method === "cancelCloudPairing") window.state = { status: "idle" };
            const reply = supported
              ? { result: method === "cancelCloudPairing" ? null : window.state }
              : { error: { code: -32601, message: "Method not found" } };
            setTimeout(() => {
              const message = { data: JSON.stringify({ jsonrpc: "2.0", id, ...reply }) };
              window.channel.dispatchEvent(new MessageEvent("message", message));
            }, 0);
          },
        });
        window.mount("settings");
      },
      { state, supported },
    );
  }
  const block = page.getByTestId("cloud-pairing-state");
  const code = page.getByTestId("cloud-pairing-code");
  const calls = () => page.evaluate(() => window.calls.length);
  const ended = () => page.evaluate(() => window.ended);

  // The setup page has no session: it asks over HTTP. window.local is what the device
  // answers, and null is a device without the route, which sends its page instead.
  async function mountSetup(view, local) {
    await page.evaluate(
      ({ view, local }) => {
        window.requests = [];
        window.ended = 0;
        window.local = local;
        window.channel = null;
        window.fetch = async (input, options = {}) => {
          const path = String(input.url ?? input);
          window.requests.push([options.method ?? "GET", path, options.body]);
          if (window.holdGet && !path.endsWith("/cancel")) {
            window.holdGet = false;
            const old = JSON.stringify(window.local);
            return new Promise(resolve => {
              window.releaseGet = () =>
                resolve(
                  new Response(old, {
                    status: 200,
                    headers: { "Content-Type": "application/json" },
                  }),
                );
            });
          }
          if (path.endsWith("/cancel")) {
            window.local = { status: "idle" };
            return new Response(null, { status: 204 });
          }
          if (window.local === 429) return new Response("{}", { status: 429 });
          if (window.local === 404) return new Response("", { status: 404 });
          if (window.local === null) return new Response("<!doctype html>", { status: 200 });
          return new Response(JSON.stringify(window.local), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        };
        window.mount(view);
      },
      { view, local },
    );
  }
  const waiting = {
    status: "pending",
    code: "HTNW-CZPD",
    askedBy: "192.0.2.5",
    expiresAt: new Date(Date.now() + 3_600_000).toISOString(),
  };
  const requests = () => page.evaluate(() => window.requests);

  // Each fix of a review has its own check, and all of them run.
  const failures = [];
  const check = async (name, run) => {
    try {
      await run();
    } catch (error) {
      failures.push(`${name}: ${error.message.split("\n")[0]}`);
    }
  };

  const soon = () => new Date(Date.now() + 600_000).toISOString();
  const shownCode = () => ({
    status: "pending",
    code: "BKRT-MQXZ",
    askedBy: "192.0.2.5",
    expiresAt: soon(),
  });
  const clockNow = () => page.evaluate(() => Date.now());
  const focused = () => page.evaluate(() => document.activeElement.textContent);

  // The settings page with its real enrollment control, and a device that answers both.
  async function mountRoute(pairing, enrollment) {
    await page.evaluate(
      ({ pairing, enrollment }) => {
        window.channel = Object.assign(new EventTarget(), {
          readyState: "open",
          send(data) {
            const { id, method } = JSON.parse(data);
            const result =
              method === "getCloudPairingState"
                ? pairing
                : method === "getCloudEnrollmentState"
                  ? enrollment
                  : method === "getCloudState"
                    ? { connected: false, url: "https://api.saved.test", appUrl: "" }
                    : "a1b2";
            setTimeout(() => {
              const message = { data: JSON.stringify({ jsonrpc: "2.0", id, result }) };
              window.channel.dispatchEvent(new MessageEvent("message", message));
            }, 0);
          },
        });
        window.mount("route");
      },
      { pairing, enrollment },
    );
    await page.clock.runFor(100);
  }
  const request = page.getByRole("button", { name: "access_enroll_title", exact: true });

  await check("a code that is only shown leaves Request enrollment", async () => {
    await mountRoute(shownCode(), { status: "idle" });
    await code.waitFor({ timeout: 5000 });
    assert.equal(await request.isDisabled(), false);
    await mountRoute(
      { status: "pending" },
      { status: "pending", byPairing: true, userCode: "DFGH-JKLM", expiresAt: soon() },
    );
    await page.getByTestId("cloud-enrollment-by-pairing").waitFor({ timeout: 5000 });
    assert.equal(await request.isDisabled(), true);
    await page.getByText("access_pairing_adding").waitFor({ timeout: 5000 });
    assert.equal(await code.count(), 0, "no code for a pairing at work");
    assert.ok(!(await page.locator("#root").textContent()).includes("DFGH-JKLM"));

    // The device gives no code at all.
    await mountRoute(
      { status: "pending" },
      { status: "pending", byPairing: true, expiresAt: soon() },
    );
    await page.getByTestId("cloud-enrollment-by-pairing").waitFor({ timeout: 5000 });
    assert.equal(await code.count(), 0, "no empty code either");
  });

  await check("the card says what the address is", async () => {
    await mount(shownCode());
    await page.clock.runFor(100);
    await page.getByText("access_pairing_request 192.0.2.5").waitFor({ timeout: 5000 });
  });

  await check("a busy setup poll is asked again", async () => {
    await mountSetup("setup", shownCode());
    await code.waitFor({ timeout: 5000 });
    await page.evaluate(() => (window.local = 429));
    await page.clock.runFor(3100);
    await page.evaluate(local => (window.local = local), shownCode());
    await page.clock.runFor(10_000);
    assert.ok((await requests()).length >= 4, "the polling stopped");
    assert.equal(await code.textContent(), "BKRT-MQXZ");
  });

  await check("an answer from before Cancel does not bring the code back", async () => {
    await mountSetup("setup", shownCode());
    await code.waitFor({ timeout: 5000 });
    await page.evaluate(() => (window.holdGet = true));
    await page.clock.runFor(3100);
    await page.getByRole("button", { name: "cancel" }).click();
    await page.clock.runFor(100);
    await page.evaluate(() => window.releaseGet());
    await page.clock.runFor(100);
    assert.equal(await code.count(), 0);
  });

  await check("a code that ran out goes, also without answers", async () => {
    const short = { ...shownCode(), expiresAt: new Date((await clockNow()) + 5000).toISOString() };
    await mount(short);
    await page.clock.runFor(100);
    await code.waitFor({ timeout: 5000 });
    await page.evaluate(() => (window.channel.send = () => {}));
    await page.clock.runFor(31_000);
    assert.equal(await code.count(), 0);
    await page.getByText("access_enroll_expired_title").waitFor({ timeout: 5000 });
    // A code that looks old when it arrives is shown: the two clocks differ.
    await mount({ ...shownCode(), expiresAt: "2001-01-01T00:00:00Z" });
    await page.clock.runFor(2000);
    assert.equal(await code.textContent(), "BKRT-MQXZ");
    assert.equal(await page.getByRole("timer").count(), 0);
  });

  await check("focus after Cancel in the settings", async () => {
    await mount(shownCode());
    await page.clock.runFor(100);
    await page.getByRole("button", { name: "cancel" }).press("Enter");
    await page.clock.runFor(100);
    assert.equal(await focused(), "access_pairing_cancelled");
  });

  await check("focus after Cancel on the setup pages", async () => {
    for (const view of ["welcome", "welcome/password"]) {
      await mountSetup(view, shownCode());
      await code.waitFor({ timeout: 5000 });
      await page.getByRole("button", { name: "cancel" }).press("Enter");
      await page.clock.runFor(100);
      assert.equal(await focused(), "access_pairing_cancelled", view);
    }
  });
  assert.deepEqual(failures, []);

  // Firmware without pairing is asked once and shows nothing.
  await mount({ status: "idle" }, { supported: false });
  await page.clock.runFor(10_000);
  assert.equal(await calls(), 1);
  assert.equal(await block.textContent(), "");

  // A pairing that a cloud starts later shows up, with who asked, and can be cancelled.
  await mount({ status: "idle" });
  await page.clock.runFor(100);
  assert.equal(await block.textContent(), "");
  await page.evaluate(() => {
    window.state = {
      status: "pending",
      code: "BKRT-MQXZ",
      askedBy: "192.0.2.5",
      expiresAt: new Date(Date.now() + 600_000).toISOString(),
    };
  });
  await page.clock.runFor(3100);
  await code.waitFor();
  assert.equal(await code.textContent(), "BKRT-MQXZ");
  assert.match(await block.textContent(), /access_pairing_request 192\.0\.2\.5/);
  assert.match(
    await page.getByRole("timer").textContent(),
    /access_enroll_expires_in (10:00|09:5\d)/,
  );
  await page.getByRole("button", { name: "cancel" }).click();
  await page.clock.runFor(100);
  await code.waitFor({ state: "detached" });
  assert.equal(await ended(), 1);

  // A pairing that a password proved has no code.
  await mount({ status: "pending" });
  await page.clock.runFor(100);
  await page.getByText("access_pairing_adding").waitFor();
  assert.equal(await code.count(), 0);
  // Firmware without the route shows nothing and is asked once.
  for (const local of [null, 404]) {
    await mountSetup("setup", local);
    await page.clock.runFor(10_000);
    assert.equal((await requests()).length, 1);
    assert.equal(await block.textContent(), "");
  }

  // Both setup pages show the code and who asked, and can cancel.
  for (const view of ["welcome", "welcome/password"]) {
    await mountSetup(view, waiting);
    await code.waitFor();
    assert.equal(await code.textContent(), "HTNW-CZPD");
    assert.match(await block.textContent(), /access_pairing_request 192\.0\.2\.5/);
    await page.getByRole("button", { name: "cancel" }).click();
    await code.waitFor({ state: "detached" });
    assert.deepEqual(
      (await requests()).find(([method]) => method === "POST"),
      ["POST", "/cloud/pairing/local/cancel", "{}"],
    );
  }

  // A pairing that sets the device up ends the route, and the page is told.
  await mountSetup("setup", waiting);
  await code.waitFor();
  await page.evaluate(() => (window.local = 404));
  await page.clock.runFor(3100);
  await code.waitFor({ state: "detached" });
  assert.equal(await ended(), 1);

  // The enrollment of a pairing shows no code to type, only who is adding and Cancel.
  await page.evaluate(() => {
    window.calls = [];
    window.enrollment = {
      status: "pending",
      byPairing: true,
      userCode: "DFGH-JKLM",
      expiresAt: new Date(Date.now() + 600_000).toISOString(),
    };
    window.channel = Object.assign(new EventTarget(), {
      readyState: "open",
      send(data) {
        const { id, method } = JSON.parse(data);
        window.calls.push(method);
        if (method === "cancelCloudEnrollment") window.enrollment = { status: "idle" };
        const result = method === "cancelCloudEnrollment" ? null : window.enrollment;
        setTimeout(() => {
          const message = { data: JSON.stringify({ jsonrpc: "2.0", id, result }) };
          window.channel.dispatchEvent(new MessageEvent("message", message));
        }, 0);
      },
    });
    window.mount("enrollment");
  });
  await page.clock.runFor(100);
  await page.getByText("access_pairing_being_added paired.test").waitFor();
  const shown = await page.locator("#root").textContent();
  assert.ok(!shown.includes("DFGH-JKLM"), "a code that cannot be typed was shown");
  assert.ok(!shown.includes("access_enroll_pending_title"));
  await page.getByRole("button", { name: "cancel" }).click();
  await page.clock.runFor(100);
  await page.getByTestId("cloud-enrollment-by-pairing").waitFor({ state: "detached" });
  assert.ok((await page.evaluate(() => window.calls)).includes("cancelCloudEnrollment"));
  assert.deepEqual(errors, []);
} finally {
  await browser.close();
}
