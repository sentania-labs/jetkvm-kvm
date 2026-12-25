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
        if (id === "\0utils") return "export const cloudAdoptUrl = () => '';";
        if (id === "\0flow") return "export const FlowPage = ({ children }) => children;";
        if (id === "\0tiles") return "export const FeatureTiles = () => null;";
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
        import WelcomeRoute, { WelcomePasswordRoute } from "../src/routes/welcome-local";
        const views = {
          settings: () => createElement(CloudPairing, {
            onPending: pending => (window.pending = pending),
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
  assert.match(await block.textContent(), /access_pairing_asked_by 192\.0\.2\.5/);
  assert.match(
    await page.getByRole("timer").textContent(),
    /access_enroll_expires_in (10:00|09:5\d)/,
  );
  assert.equal(await page.evaluate(() => window.pending), true);
  await page.getByRole("button", { name: "cancel" }).click();
  await page.clock.runFor(100);
  await code.waitFor({ state: "detached" });
  assert.equal(await ended(), 1);
  assert.equal(await page.evaluate(() => window.pending), false);

  // A pairing that a password proved has no code.
  await mount({ status: "pending" });
  await page.clock.runFor(100);
  await page.getByText("access_pairing_adding").waitFor();
  assert.equal(await code.count(), 0);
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
          if (path.endsWith("/cancel")) {
            window.local = { status: "idle" };
            return new Response(null, { status: 204 });
          }
          if (window.local === 404) return new Response("", { status: 404 });
          if (window.local === null) return new Response("<!doctype html>", { status: 200 });
          return new Response(JSON.stringify(window.local), { status: 200 });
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
    assert.match(await block.textContent(), /access_pairing_asked_by 192\.0\.2\.5/);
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
