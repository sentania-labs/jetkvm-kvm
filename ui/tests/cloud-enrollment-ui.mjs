import assert from "node:assert/strict";
import { statSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { chromium } from "playwright";
import { rolldown } from "rolldown";

const src = fileURLToPath(new URL("../src/", import.meta.url));
const entry = fileURLToPath(new URL("./cloud-enrollment-ui-entry.ts", import.meta.url));
const aliases = { "@components/": "components/", "@hooks/": "hooks/", "@/": "" };
const mocks = {
  "@hooks/stores": "\0stores",
  "@/main": "\0main",
  "./adopt": "\0adopt",
  "@localizations/messages.js": "\0messages",
  "@localizations/runtime.js": "\0runtime",
  "@/notifications": "\0notifications",
  "@/utils": "\0utils",
  "@components/ExtraCaSection": "\0extra-ca",
};

const bundle = await rolldown({
  input: entry,
  checks: { moduleLevelDirective: false },
  transform: {
    define: {
      "process.env.NODE_ENV": '"production"',
      "import.meta.env": '{ "MODE": "cloud-test", "VITE_CLOUD_API": "https://api.cloud.test" }',
      "import.meta.hot": "undefined",
    },
  },
  plugins: [
    {
      name: "cloud-enrollment-test-env",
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
        // The RPC hook is the real one. It sends over window.channel.
        if (id === "\0stores")
          return `
        export const useRTCStore = () => ({ rpcDataChannel: window.channel });
        export const useFailsafeModeStore = () => ({ isFailsafeMode: false, reason: "" });
      `;
        if (id === "\0main") return "export const isOnDevice = true;";
        if (id === "\0adopt") return "export {};";
        // The extra CA section has its own test. Here it would only add its requests.
        if (id === "\0extra-ca") return "export const ExtraCaSection = () => null;";
        if (id === "\0messages")
          return `export const m = new Proxy({}, { get: (_, name) => params =>
            [name, ...Object.values(params ?? {})].join(" ") });`;
        if (id === "\0runtime") return 'export const getLocale = () => "en";';
        if (id === "\0notifications")
          return "export default { error: text => window.notified.push(text) };";
        if (id === "\0utils")
          return `
        export const formatters = { timeAgo: () => "earlier" };
        export const cloudAdoptUrl = () => "#adopting";
        export const isMac = false;
      `;
        if (id === entry)
          return `
        import { createElement, useState } from "react";
        import { createRoot } from "react-dom/client";
        import { flushSync } from "react-dom";
        import { createMemoryRouter, RouterProvider } from "react-router";
        import { AddDeviceByCode } from "../src/components/AddDeviceByCode";
        import { CloudEnrollment } from "../src/components/CloudEnrollment";
        import Settings from "../src/routes/devices.$id.settings.access.cloud";
        function Cloud() {
          const [open, setOpen] = useState(true);
          window.reopen = () => flushSync(() => setOpen(true));
          return createElement(AddDeviceByCode, {
            open,
            onClose: () => (window.dismissed++, setOpen(false)),
            onAdded: () => window.added++,
          });
        }
        const views = {
          device: () => createElement(CloudEnrollment, {
            cloudApiUrl: "https://api.cloud.test",
            cloudAppUrl: "https://cloud.test",
            savedApiUrl: "https://api.saved.test",
            savedAppUrl: "https://saved.test",
            onApproved: () => window.approved++,
          }),
          settings: () => createElement(Settings),
          cloud: () => createElement(Cloud),
        };
        let root = null;
        window.mount = view => {
          root = createRoot(document.getElementById("root"));
          const router = createMemoryRouter([{ path: "*", element: views[view]() }]);
          flushSync(() => root.render(createElement(RouterProvider, { router })));
        };
        window.unmount = () => flushSync(() => root.unmount());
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
  page.on("pageerror", error => console.error(error));
  // The deadlines are long. The tests move the page's clock past them.
  await page.clock.install();
  await page.setContent('<div id="root"></div>');
  await page.addScriptTag({ content: output[0].code });
  await page.evaluate(() => {
    window.channel = Object.assign(new EventTarget(), {
      readyState: "open",
      send(data) {
        const { id, method, params } = JSON.parse(data);
        window.calls.push([method, params]);
        if (window.unsendable.includes(method)) throw new Error("the channel is closed");
        if (window.silent.includes(method)) return;
        const answer = window.device(method, params);
        const reply = answer?.error ? answer : { result: answer };
        setTimeout(() => {
          const message = { data: JSON.stringify({ jsonrpc: "2.0", id, ...reply }) };
          window.channel.dispatchEvent(new MessageEvent("message", message));
        }, 0);
      },
    });
  });

  // The device answers from window.state, the way the firmware keeps the enrollment.
  // It says nothing to the methods in window.silent, and those in
  // window.unsendable cannot be sent at all.
  async function mountDevice(
    state,
    { startError, supported = true, silent = [], view = "device", cloudStates = [] } = {},
  ) {
    await page.evaluate(
      ({ state, startError, supported, silent, view, cloudStates }) => {
        window.calls = [];
        window.notified = [];
        window.approved = 0;
        window.state = state;
        window.silent = silent;
        window.unsendable = [];
        window.device = (method, params) => {
          if (method === "setCloudUrl") return null;
          if (method === "getDeviceID") return "a1b2c3d4e5f60718";
          if (method === "startCloudAdoption") return "adoption-code";
          if (method === "getCloudState")
            return (
              cloudStates.shift() ?? {
                connected: false,
                url: "https://api.saved.test",
                appUrl: "https://saved.test",
              }
            );
          if (!supported) return { error: { code: -32601, message: "Method not found" } };
          if (method === "getCloudEnrollmentState") return window.state;
          if (method === "cancelCloudEnrollment")
            return ((window.state = { status: "idle" }), null);
          if (startError)
            return { error: { code: -32603, message: "Internal error", data: startError } };
          const started = {
            userCode: "BKRT-MQXZ",
            expiresAt: new Date(Date.now() + 872_000).toISOString(),
          };
          window.state = { status: "pending", ...started, screenSent: params.sendScreen };
          return { ...started, interval: 5 };
        };
        window.mount(view);
      },
      { state, startError, supported, silent, view, cloudStates },
    );
  }
  const unmount = () => page.evaluate(() => window.unmount());
  const calls = method =>
    page.evaluate(
      method => window.calls.filter(call => call[0] === method).map(call => call[1]),
      method,
    );
  const request = page.getByRole("button", { name: "access_enroll_title", exact: true });
  const code = page.getByTestId("cloud-enrollment-code");
  const outcome = page.getByTestId("cloud-enrollment-state");

  await mountDevice({ status: "idle" }, { supported: false });
  await page.waitForFunction(() => window.calls.length > 0);
  assert.equal(await request.count(), 0, "device: no request on firmware that cannot enroll");
  await unmount();

  await mountDevice({ status: "idle" });
  const sendScreen = page.getByRole("checkbox", { name: "access_enroll_send_screen" });
  assert.equal(await sendScreen.isChecked(), true, "device: the image is sent by default");
  await request.click();
  assert.equal(await code.textContent(), "BKRT-MQXZ");
  assert.deepEqual(
    await calls("setCloudUrl"),
    [{ apiUrl: "https://api.cloud.test", appUrl: "https://cloud.test" }],
    "device: the cloud on the page is the one that is asked",
  );
  assert.deepEqual(await calls("startCloudEnrollment"), [{ sendScreen: true }]);
  assert.match(await outcome.textContent(), /access_enroll_waiting cloud\.test/);
  assert.match(await page.getByRole("timer").textContent(), /access_enroll_expires_in 14:\d\d/);
  await page.getByText("access_enroll_screen_sent").waitFor();
  assert.equal(await request.isDisabled(), true, "device: one request at a time");
  assert.equal(await sendScreen.count(), 0, "device: no image choice while a request waits");
  assert.equal(
    await page.evaluate(() =>
      document.activeElement.contains(document.querySelector("[role=timer]")),
    ),
    true,
    "device: focus moves to the code",
  );

  await page.getByRole("button", { name: "cancel" }).click();
  await code.waitFor({ state: "detached" });
  assert.deepEqual(await calls("cancelCloudEnrollment"), [{}]);
  assert.equal(
    await request.evaluate(button => button === document.activeElement),
    true,
    "device: focus returns to the request after a cancel",
  );

  await sendScreen.uncheck();
  await request.click();
  await code.waitFor();
  assert.deepEqual((await calls("startCloudEnrollment")).at(-1), { sendScreen: false });
  assert.equal(
    await page.getByText("access_enroll_screen_sent").count(),
    0,
    "device: no word of an image that was not sent",
  );
  await unmount();

  const pending = {
    status: "pending",
    userCode: "HTNW-CZPD",
    expiresAt: new Date(Date.now() + 300_000).toISOString(),
  };
  const cancel = page.getByRole("button", { name: "cancel" });
  await mountDevice(pending);
  assert.equal(await code.textContent(), "HTNW-CZPD", "device: a pending code survives a reload");
  assert.deepEqual(
    await calls("startCloudEnrollment"),
    [],
    "device: a reload asks for no new code",
  );

  await page.evaluate(() => (window.state = { status: "rejected" }));
  await page.getByText("access_enroll_rejected_title").waitFor();
  assert.equal(await code.count(), 0);
  await page.evaluate(() => (window.state = { status: "idle" }));
  await outcome.getByRole("button", { name: "access_enroll_title" }).click();
  assert.equal(
    await code.textContent(),
    "BKRT-MQXZ",
    "device: a rejected request can be made again",
  );
  await unmount();

  await mountDevice({ status: "expired" });
  await page.getByText("access_enroll_expired_title").waitFor();
  await page.getByRole("button", { name: "access_enroll_new_code" }).click();
  assert.equal(await code.textContent(), "BKRT-MQXZ", "device: an expired code can be replaced");
  await unmount();

  await mountDevice({ status: "idle" }, { startError: "the cloud already has this device" });
  await request.click();
  await page.getByText("access_enroll_refused_title").waitFor();
  await page.getByText("the cloud already has this device").waitFor();
  assert.equal(
    await outcome.getByText(/access_enroll_failed/).count(),
    0,
    "device: a refusal by a cloud that answered is not blamed on the network",
  );
  await unmount();

  await mountDevice(
    { status: "idle" },
    { startError: "failed to reach the cloud: dial tcp: no route to host" },
  );
  await request.click();
  await page.getByText("access_enroll_failed_title").waitFor();
  await page.getByText("access_enroll_failed_description").waitFor();
  await unmount();

  await mountDevice({ ...pending });
  await code.waitFor();
  await page.evaluate(() => (window.state = { status: "approved" }));
  await page.waitForFunction(() => window.approved === 1);
  assert.equal(await code.count(), 0, "device: an approved request shows no code");
  await unmount();

  // No answer from the device: every request has a deadline, and says so.
  const noAnswer = outcome.getByText("access_enroll_no_answer");
  const tryAgain = outcome.getByRole("button", { name: "access_tls_tailscale_try_again" });
  for (const method of ["setCloudUrl", "startCloudEnrollment"]) {
    await mountDevice({ status: "idle" }, { silent: [method] });
    await request.click();
    await page.clock.runFor(31_000);
    await noAnswer.waitFor();
    assert.equal(await request.isEnabled(), true, `device: a lost ${method} reply ends the wait`);
    await page.evaluate(() => (window.silent = []));
    await tryAgain.click();
    assert.equal(await code.textContent(), "BKRT-MQXZ", "device: the request can be made again");
    await unmount();
  }

  // The device made the request and only its answer was lost: the code shows.
  await mountDevice({ status: "idle" }, { silent: ["startCloudEnrollment"] });
  await request.click();
  await page.evaluate(() => (window.state = { status: "pending", userCode: "LOST-RPLY" }));
  await page.clock.runFor(31_000);
  assert.equal(await code.textContent(), "LOST-RPLY");
  await page.evaluate(() => (window.state = { status: "rejected" }));
  await page.getByText("access_enroll_rejected_title").waitFor();
  assert.equal(await noAnswer.count(), 0, "device: the lost answer is no longer the news");
  await unmount();

  // A cancel that cannot be sent, or that gets no answer, says so.
  await mountDevice({ ...pending });
  await code.waitFor();
  await page.evaluate(() => (window.unsendable = ["cancelCloudEnrollment"]));
  await cancel.click();
  await page.waitForFunction(() => window.notified.includes("access_enroll_no_answer"));
  assert.equal(await code.count(), 1, "device: a cancel that cannot be sent keeps the code");
  await page.evaluate(
    () => ((window.unsendable = []), (window.silent = ["cancelCloudEnrollment"])),
  );
  await cancel.click();
  assert.equal(await cancel.isDisabled(), true, "device: one cancel at a time");
  await page.clock.runFor(11_000);
  assert.equal((await calls("cancelCloudEnrollment")).length, 2);
  assert.deepEqual(
    await page.evaluate(() => window.notified),
    ["access_enroll_no_answer", "access_enroll_no_answer"],
    "device: a cancel without a reply says so",
  );
  assert.equal(await cancel.isEnabled(), true);
  await unmount();

  // The state is asked once at a time, and a lost answer shows.
  await mountDevice({ ...pending });
  await code.waitFor();
  await page.evaluate(() => ((window.calls = []), (window.silent = ["getCloudEnrollmentState"])));
  await page.clock.runFor(9_000);
  assert.equal(
    (await calls("getCloudEnrollmentState")).length,
    1,
    "device: no second state request while one waits",
  );
  await page.clock.runFor(4_000);
  await outcome.getByRole("alert").getByText("access_enroll_no_answer").waitFor();
  assert.equal(await code.count(), 1);
  await page.evaluate(() => ((window.silent = []), (window.state = { status: "expired" })));
  await outcome.getByRole("button", { name: "retry" }).click();
  await page.getByText("access_enroll_expired_title").waitFor();
  await unmount();

  // Leaving the page ends the poll.
  await mountDevice({ ...pending });
  await code.waitFor();
  await unmount();
  await page.evaluate(() => (window.calls = []));
  await page.clock.runFor(10_000);
  assert.deepEqual(await calls("getCloudEnrollmentState"), [], "device: no poll after the page");

  // The state cannot be read at all: the section says so and offers to ask again.
  await mountDevice({ status: "idle" }, { silent: ["getCloudEnrollmentState"] });
  await page.clock.runFor(11_000);
  await outcome.getByRole("alert").getByText("access_enroll_no_answer").waitFor();
  assert.equal(await request.isDisabled(), true);
  await page.evaluate(() => (window.silent = []));
  await outcome.getByRole("button", { name: "retry" }).click();
  await request.click();
  assert.equal(await code.textContent(), "BKRT-MQXZ");
  await unmount();

  // The settings page around the request: the waiting message names the cloud
  // that got the code, whatever the field says later.
  const saved = { connected: false, url: "https://api.saved.test", appUrl: "https://saved.test" };
  const appUrl = page.getByRole("textbox", { name: "access_cloud_app_url_label" });
  const adopt = page.getByRole("button", { name: "access_adopt_kvm" });

  await mountDevice({ status: "idle" }, { view: "settings" });
  await appUrl.fill("https://first.test");
  await request.click();
  await code.waitFor();
  assert.deepEqual((await calls("setCloudUrl")).at(-1).appUrl, "https://first.test");
  await appUrl.fill("https://second.test");
  assert.match(
    await outcome.textContent(),
    /access_enroll_waiting first\.test/,
    "settings: the waiting message names the cloud that got the code",
  );

  // The sign-in adoption does nothing while a request waits, and says why.
  await adopt.click();
  await page.waitForFunction(() => window.notified.includes("access_enroll_adopt_blocked"));
  assert.deepEqual(
    [(await calls("startCloudAdoption")).length, (await calls("setCloudUrl")).length],
    [0, 1],
    "settings: no sign-in adoption while a request waits",
  );
  await cancel.click();
  await code.waitFor({ state: "detached" });
  await adopt.click();
  await page.waitForFunction(() => window.calls.some(call => call[0] === "startCloudAdoption"));
  await unmount();

  // The page is opened again, or the device restarted, while the code waits for days.
  for (const view of ["device", "settings"]) {
    const twoDays = await page.evaluate(() => new Date(Date.now() + 172_800_000).toISOString());
    await mountDevice({ ...pending, expiresAt: twoDays }, { view });
    await code.waitFor();
    assert.equal(await code.textContent(), pending.userCode, `${view}: the code is still there`);
    assert.match(await outcome.textContent(), /access_enroll_expires_in (48:00:00|47:59:\d\d)/);
    assert.deepEqual(await calls("startCloudEnrollment"), [], `${view}: no new request`);
    await unmount();
  }

  // A code that waited before the page opened went to the cloud the device has saved.
  await mountDevice({ ...pending }, { view: "settings" });
  await code.waitFor();
  await appUrl.fill("https://second.test");
  assert.match(
    await outcome.textContent(),
    /access_enroll_waiting saved\.test/,
    "settings: a code found on the device waits on the cloud the device has saved",
  );

  // Approved, and the first reads of the cloud state fail: the page keeps asking.
  await page.evaluate(() => (window.calls = []));
  await unmount();
  const noCloudState = { error: { code: -32603, message: "Internal error" } };
  await mountDevice(
    { ...pending },
    { view: "settings", cloudStates: [saved, noCloudState, noCloudState] },
  );
  await code.waitFor();
  await page.evaluate(() => (window.state = { status: "approved" }));
  await outcome.getByText("access_enroll_approved_title").waitFor();
  assert.equal(await request.isDisabled(), true, "settings: no new request once approved");
  await page.evaluate(() => {
    const cloudState = window.device;
    window.device = (method, params) =>
      method === "getCloudState" && window.calls.filter(call => call[0] === method).length > 3
        ? { connected: true, url: "https://api.saved.test", appUrl: "https://saved.test" }
        : cloudState(method, params);
  });
  await page.getByText("access_adopted_message").waitFor();
  await unmount();

  // The cloud answers from window.routes: a status or a body per route. The
  // routes in window.held answer only when window.release is called, and an
  // aborted request fails the way fetch fails it.
  async function mountCloud(routes) {
    await page.evaluate(routes => {
      window.requests = [];
      window.dismissed = 0;
      window.added = 0;
      window.routes = routes;
      window.held = [];
      window.waiting = [];
      window.release = () => window.waiting.splice(0).forEach(answer => answer());
      URL.createObjectURL = () =>
        "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7";
      const json = { "Content-Type": "application/json" };
      window.fetch = (url, options = {}) =>
        new Promise((resolve, reject) => {
          const { pathname, searchParams } = new URL(url);
          const route = pathname.split("/").pop();
          const body = options.body ? JSON.parse(options.body) : Object.fromEntries(searchParams);
          window.requests.push([options.method, route, body, options.credentials]);
          const answer = window.routes[route];
          const respond = () => {
            if (route === "screen" && answer === 200)
              resolve(new Response(new Blob(["image"], { type: "image/jpeg" })));
            // A cloud that has no such route answers with a page, not with its JSON error.
            else if (answer === "no route")
              resolve(new Response("<pre>Cannot GET</pre>", { status: 404 }));
            else if (typeof answer === "number")
              resolve(new Response("{}", { status: answer, headers: json }));
            else resolve(new Response(JSON.stringify(answer), { headers: json }));
          };
          options.signal?.addEventListener("abort", () => reject(options.signal.reason));
          if (window.held.includes(route)) window.waiting.push(respond);
          else respond();
        });
      window.mount("cloud");
    }, routes);
  }
  const requests = () => page.evaluate(() => window.requests);
  const found = {
    deviceId: "a1b2c3d4e5f60718",
    createdAt: "2026-01-01T14:02:00Z",
    expiresAt: "2026-01-01T14:17:00Z",
    hasScreen: true,
  };
  const codeField = page.getByRole("textbox", { name: "cloud_enroll_code_label" });
  const nameField = page.getByRole("textbox", { name: "cloud_enroll_name_label" });
  const alert = page.getByRole("alert");

  await mountCloud({ lookup: 404 });
  assert.equal(await codeField.evaluate(field => field === document.activeElement), true);
  await codeField.fill("zzzz1234");
  await codeField.press("Enter");
  await alert.getByText("cloud_enroll_invalid").waitFor();
  assert.equal(await codeField.getAttribute("aria-invalid"), "true");
  assert.equal(await codeField.getAttribute("aria-describedby"), await alert.getAttribute("id"));
  await codeField.fill("zzzz123");
  assert.equal(await alert.textContent(), "", "cloud: typing clears the message");
  await unmount();

  await mountCloud({
    lookup: found,
    screen: 200,
    claim: { deviceId: found.deviceId, name: "Rack 2" },
  });
  await codeField.fill(" bkrtmqxz");
  await page.getByRole("button", { name: "cloud_enroll_find" }).click();
  await nameField.waitFor();
  assert.equal(await nameField.evaluate(field => field === document.activeElement), true);
  await page.getByRole("img", { name: "cloud_enroll_screen_alt" }).waitFor();
  await page.getByText("a1b2c3d4e5f60718").waitFor();
  assert.equal(
    await page.evaluate(() => window.added),
    0,
    "cloud: finding a device claims nothing",
  );
  await nameField.fill(" Rack 2 ");
  await nameField.press("Enter");
  await page.getByRole("status").getByText("cloud_enroll_added Rack 2").waitFor();
  assert.deepEqual(await page.evaluate(() => [window.added, window.dismissed]), [1, 1]);
  assert.deepEqual(await requests(), [
    ["GET", "lookup", { userCode: "BKRT-MQXZ" }, "include"],
    ["GET", "screen", { userCode: "BKRT-MQXZ" }, "include"],
    ["POST", "claim", { userCode: "BKRT-MQXZ", name: "Rack 2" }, "include"],
  ]);
  await unmount();

  await mountCloud({ lookup: { ...found, hasScreen: false }, claim: 404 });
  await codeField.fill("BKRT-MQXZ");
  await codeField.press("Enter");
  await nameField.waitFor();
  assert.equal(await page.getByRole("img").count(), 0, "cloud: no image when none was sent");
  await nameField.press("Enter");
  await alert.getByText("cloud_enroll_invalid").waitFor();
  assert.equal(await codeField.inputValue(), "BKRT-MQXZ", "cloud: an expired code is asked again");
  assert.deepEqual((await requests()).at(-1)[2], { userCode: "BKRT-MQXZ" }, "cloud: no empty name");
  await unmount();

  for (const [status, message] of [
    [409, "cloud_enroll_already_adopted"],
    [429, "cloud_enroll_rate_limited"],
    [500, "cloud_enroll_failed"],
  ]) {
    await mountCloud({ lookup: found, screen: 404, claim: status });
    await codeField.fill("BKRT-MQXZ");
    await codeField.press("Enter");
    await nameField.press("Enter");
    await alert.getByText(message).waitFor();
    assert.equal(await nameField.count(), 1, `cloud: ${status} keeps the device on the page`);
    await unmount();
  }

  // A cloud that has no lookup is not a wrong code.
  await mountCloud({ lookup: "no route" });
  await codeField.fill("BKRT-MQXZ");
  await codeField.press("Enter");
  await alert.getByText("cloud_enroll_no_lookup").waitFor();
  await unmount();

  // An answer that comes after the form was closed and opened again is dropped.
  const find = page.getByRole("button", { name: "cloud_enroll_find" });
  const formCancel = page.getByRole("button", { name: "cancel" });
  await mountCloud({ lookup: found, screen: 404, claim: { deviceId: found.deviceId, name: null } });
  await page.evaluate(() => (window.held = ["lookup"]));
  await codeField.fill("BKRT-MQXZ");
  await find.click();
  await page.waitForFunction(() => window.waiting.length === 1);
  assert.equal(
    await codeField.getAttribute("readonly"),
    "",
    "cloud: no other code during a lookup",
  );
  await formCancel.click();
  await page.evaluate(() => window.reopen());
  await codeField.fill("HTNW-CZPD");
  await page.evaluate(() => window.release());
  await page.clock.runFor(100);
  assert.equal(await nameField.count(), 0, "cloud: the device of an abandoned lookup is not shown");
  assert.equal(await codeField.inputValue(), "HTNW-CZPD");
  assert.equal(await find.isEnabled(), true);

  // The same for a claim.
  await page.evaluate(() => (window.held = ["claim"]));
  await find.click();
  await nameField.press("Enter");
  await page.waitForFunction(() => window.waiting.length === 1);
  await formCancel.click();
  await page.evaluate(() => window.reopen());
  await codeField.fill("QVSL-RGHN");
  await page.evaluate(() => window.release());
  await page.clock.runFor(100);
  assert.equal(
    await codeField.inputValue(),
    "QVSL-RGHN",
    "cloud: an abandoned claim closes nothing",
  );
  assert.deepEqual(await page.evaluate(() => [window.added, window.dismissed]), [0, 2]);
  assert.equal(await page.getByRole("status").textContent(), "");
  await unmount();

  // No answer from the cloud: the wait ends, and the same button asks again.
  await mountCloud({ lookup: found, screen: 404 });
  await page.evaluate(() => (window.held = ["lookup"]));
  await codeField.fill("BKRT-MQXZ");
  await find.click();
  await page.clock.runFor(16_000);
  await alert.getByText("cloud_enroll_no_answer").waitFor();
  await page.evaluate(() => (window.held = []));
  await find.click();
  await nameField.waitFor();
  await unmount();

  // The image that was asked for cannot be had: a placeholder, and no time of a picture.
  await mountCloud({ lookup: found, screen: 404 });
  await codeField.fill("BKRT-MQXZ");
  await find.click();
  await page.getByText("cloud_enroll_screen_unavailable").waitFor();
  assert.equal(await page.getByRole("img").count(), 0);
  assert.equal(await page.getByText("cloud_enroll_screen_at").count(), 0);
  await unmount();

  // The same code found a second time never shows the picture of the first time.
  await mountCloud({ lookup: found, screen: 200 });
  await codeField.fill("BKRT-MQXZ");
  await find.click();
  await page.getByRole("img", { name: "cloud_enroll_screen_alt" }).waitFor();
  await formCancel.click();
  await page.evaluate(
    () => ((window.routes.screen = 404), (window.held = ["screen"]), window.reopen()),
  );
  await codeField.fill("BKRT-MQXZ");
  await find.click();
  await nameField.waitFor();
  assert.equal(
    await page.getByRole("img").count(),
    0,
    "cloud: no picture left from the last lookup",
  );
  await page.evaluate(() => window.release());
  await page.getByText("cloud_enroll_screen_unavailable").waitFor();
  await unmount();

  console.log("Cloud enrollment: device request and outcomes, add device by code: OK");
} finally {
  await browser.close();
}
