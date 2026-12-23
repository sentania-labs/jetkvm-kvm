import assert from "node:assert/strict";
import { statSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { chromium } from "playwright";
import { rolldown } from "rolldown";

const src = fileURLToPath(new URL("../src/", import.meta.url));
const entry = fileURLToPath(new URL("./cloud-pending-devices-entry.ts", import.meta.url));
const aliases = { "@components/": "components/", "@/": "" };
const mocks = {
  "@localizations/messages.js": "\0messages",
  "@localizations/runtime.js": "\0runtime",
  "@/utils": "\0utils",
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
      name: "cloud-pending-devices-test-env",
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
        if (id === "\0messages")
          return `export const m = new Proxy({}, { get: (_, name) => params =>
            [name, ...Object.values(params ?? {})].join(" ") });`;
        if (id === "\0runtime") return 'export const getLocale = () => "en";';
        if (id === "\0utils") return 'export const formatters = { timeAgo: () => "earlier" };';
        if (id === entry)
          return `
        import { createElement } from "react";
        import { createRoot } from "react-dom/client";
        import { flushSync } from "react-dom";
        import { createMemoryRouter, RouterProvider } from "react-router";
        import { PendingDevices } from "../src/components/PendingDevices";
        let root = null;
        window.mount = () => {
          root = createRoot(document.getElementById("root"));
          const element = createElement(PendingDevices, { onAdded: () => window.added++ });
          const router = createMemoryRouter([{ path: "*", element }]);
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

const enrollment = (userCode, deviceId, hasScreen = true) => ({
  userCode,
  deviceId,
  createdAt: "2026-01-01T14:02:00Z",
  expiresAt: "2026-01-01T14:17:00Z",
  hasScreen,
});
const three = [
  enrollment("BKRT-MQXZ", "a1b2c3d4e5f60718"),
  enrollment("HTNW-CZPD", "9f8e7d6c5b4a3210"),
  enrollment("QVSL-RGHN", "5c0de1b7a2f49e36", false),
];

const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true });
try {
  const page = await browser.newPage();
  page.on("pageerror", error => console.error(error));
  // The deadlines are long. The tests move the page's clock past them.
  await page.clock.install();
  await page.setContent('<div id="root"></div>');
  await page.addScriptTag({ content: output[0].code });

  // The cloud keeps window.pending and refuses the claims listed in window.refused.
  // window.answers gives a route another status than 200. A route in window.held,
  // or a claim of a code in it, answers only when window.release is called, with
  // what the cloud knew when it was asked. An aborted request fails as in fetch.
  async function mount({ pendingList = true, pending = three, refused = {}, answers = {} } = {}) {
    await page.evaluate(
      ({ pendingList, pending, refused, answers }) => {
        window.requests = [];
        window.added = 0;
        window.pending = pending;
        window.refused = refused;
        window.answers = answers;
        window.held = [];
        window.waiting = [];
        window.release = () => window.waiting.splice(0).forEach(answer => answer());
        URL.createObjectURL = () =>
          "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7";
        const json = (body, status = 200) =>
          new Response(status === 204 ? null : JSON.stringify(body), {
            status,
            headers: { "Content-Type": "application/json" },
          });
        const answer = (route, body) => {
          const drop = () =>
            (window.pending = window.pending.filter(one => one.userCode !== body.userCode));
          if (window.answers[route]) return json({}, window.answers[route]);
          if (route === "settings") return json({ pendingList });
          if (route === "enrollments") return pendingList ? json(window.pending) : json({}, 404);
          if (route === "screen") return new Response(new Blob(["image"], { type: "image/jpeg" }));
          if (route === "reject") return (drop(), json(null, 204));
          if (window.refused[body.userCode]) return json({}, window.refused[body.userCode]);
          drop();
          return json({ deviceId: "id", name: body.name ?? null });
        };
        window.fetch = (url, options = {}) =>
          new Promise((resolve, reject) => {
            const { pathname } = new URL(url);
            const route = pathname.split("/").pop();
            const body = options.body ? JSON.parse(options.body) : undefined;
            if (options.method === "POST") window.requests.push([route, body]);
            else window.requests.push([route]);
            options.signal?.addEventListener("abort", () => reject(options.signal.reason));
            if (!window.held.includes(route) && !window.held.includes(body?.userCode))
              return resolve(answer(route, body));
            const known = route === "enrollments" ? answer(route, body) : null;
            window.waiting.push(() => resolve(known ?? answer(route, body)));
          });
        window.mount();
      },
      { pendingList, pending, refused, answers },
    );
  }
  const unmount = () => page.evaluate(() => window.unmount());
  const posts = () => page.evaluate(() => window.requests.filter(request => request.length === 2));
  const rows = page.getByRole("listitem");
  const row = code => page.getByTestId(`pending-device-${code}`);
  const approveSelected = page.getByRole("button", { name: "cloud_pending_approve_selected" });

  await mount({ pendingList: false });
  await page.waitForFunction(() => window.requests.length > 0);
  await page.waitForTimeout(100);
  assert.equal(await page.getByText("cloud_pending_title").count(), 0, "no list when it is off");
  assert.deepEqual(await page.evaluate(() => window.requests), [["settings"]]);
  await unmount();

  await mount({ pending: [] });
  await page.getByText("cloud_pending_empty_title").waitFor();
  await unmount();

  await mount();
  await rows.nth(2).waitFor();
  assert.equal(await rows.count(), 3);
  await row("QVSL-RGHN").getByText("cloud_pending_no_signal").waitFor();
  assert.equal(await row("QVSL-RGHN").getByRole("img").count(), 0);
  assert.equal(
    await approveSelected.isDisabled(),
    true,
    "nothing to approve until a row is chosen",
  );

  const enlarge = page.getByRole("button", { name: "cloud_pending_enlarge BKRT-MQXZ" });
  await enlarge.focus();
  await page.keyboard.press("Enter");
  const dialog = page.getByRole("dialog", { name: "cloud_pending_preview_title BKRT-MQXZ" });
  await dialog.getByRole("img", { name: "cloud_enroll_screen_alt" }).waitFor();
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "detached" });
  assert.equal(
    await enlarge.evaluate(button => button === document.activeElement),
    true,
    "Escape closes the preview and focus returns to the thumbnail",
  );

  await page.getByRole("textbox", { name: "cloud_pending_name_for BKRT-MQXZ" }).fill(" Rack 2 ");
  await page.getByRole("button", { name: "cloud_pending_approve_code BKRT-MQXZ" }).click();
  await row("BKRT-MQXZ").waitFor({ state: "detached" });
  await page.getByRole("button", { name: "cloud_pending_reject_code HTNW-CZPD" }).click();
  await row("HTNW-CZPD").waitFor({ state: "detached" });
  assert.deepEqual(await posts(), [
    ["claim", { userCode: "BKRT-MQXZ", name: "Rack 2" }],
    ["reject", { userCode: "HTNW-CZPD" }],
  ]);
  assert.equal(await page.evaluate(() => window.added), 1, "only an approval adds a device");
  await unmount();

  await mount({ refused: { "HTNW-CZPD": 404 } });
  await rows.nth(2).waitFor();
  for (const code of ["QVSL-RGHN", "BKRT-MQXZ", "HTNW-CZPD"]) {
    await page.getByRole("checkbox", { name: `cloud_pending_select ${code}` }).check();
  }
  await approveSelected.click();
  const status = page.getByRole("status");
  await status.getByText("cloud_pending_failed HTNW-CZPD").waitFor();
  await status.getByText("cloud_pending_approved BKRT-MQXZ, QVSL-RGHN").waitFor();
  assert.deepEqual(
    (await posts()).map(([route, body]) => [route, body.userCode]),
    [
      ["claim", "BKRT-MQXZ"],
      ["claim", "HTNW-CZPD"],
      ["claim", "QVSL-RGHN"],
    ],
    "the selected devices are claimed one after another, in the order of the list",
  );
  assert.equal(await rows.count(), 1, "the device that failed stays");
  await row("HTNW-CZPD").getByRole("alert").getByText("cloud_enroll_invalid").waitFor();
  assert.equal(
    await page.getByRole("checkbox", { name: "cloud_pending_select HTNW-CZPD" }).isChecked(),
    true,
    "the device that failed stays selected",
  );
  assert.equal(await page.evaluate(() => window.added), 2);

  await page.evaluate(enrollment => (window.pending = [enrollment]), three[2]);
  await row("QVSL-RGHN").waitFor({ timeout: 10_000 });
  assert.equal(await rows.count(), 1, "the list follows the cloud while the page is open");
  await unmount();

  // What the page keeps for a row belongs to one enrollment, not to its code.
  const check = code => page.getByRole("checkbox", { name: `cloud_pending_select ${code}` });
  const nameOf = code => page.getByRole("textbox", { name: `cloud_pending_name_for ${code}` });
  const approve = code => page.getByRole("button", { name: `cloud_pending_approve_code ${code}` });
  const title = page.getByText("cloud_pending_title");
  const listed = () =>
    page.evaluate(() => window.requests.filter(([route]) => route === "enrollments").length);
  await mount();
  await nameOf("BKRT-MQXZ").fill("Rack 2");
  await check("BKRT-MQXZ").check();
  await page.evaluate(() => (window.pending = []));
  await page.getByText("cloud_pending_empty_title").waitFor();
  await page.evaluate(other => (window.pending = [other]), {
    ...three[0],
    deviceId: "0f1e2d3c4b5a6978",
    createdAt: "2026-01-01T14:30:00Z",
  });
  await row("BKRT-MQXZ").waitFor();
  assert.equal(await check("BKRT-MQXZ").isChecked(), false, "another device is not selected");
  assert.equal(await nameOf("BKRT-MQXZ").inputValue(), "", "another device has no name yet");
  assert.equal(await approveSelected.isDisabled(), true);
  await unmount();

  // The list is asked once at a time, and a list from before an approval is not shown.
  await mount();
  await rows.nth(2).waitFor();
  await page.evaluate(() => ((window.requests = []), (window.held = ["enrollments"])));
  await page.clock.runFor(9_000);
  assert.equal(await listed(), 1, "no second list request while one waits");
  await approve("BKRT-MQXZ").click();
  await row("BKRT-MQXZ").waitFor({ state: "detached" });
  await page.evaluate(() => window.release());
  await page.waitForTimeout(300);
  assert.equal(await row("BKRT-MQXZ").count(), 0, "an older list does not bring the device back");
  await unmount();

  // The cloud stops listing: the rows and their buttons go, and so does the poll.
  await mount();
  await rows.nth(2).waitFor();
  await page.evaluate(() => (window.answers = { enrollments: 404 }));
  await title.waitFor({ state: "detached" });
  assert.equal(await rows.count(), 0);
  await page.evaluate(() => (window.requests = []));
  await page.clock.runFor(9_000);
  assert.deepEqual(await page.evaluate(() => window.requests), []);
  await unmount();

  // A cloud that fails for a moment is asked again.
  await mount({ answers: { settings: 503 } });
  await page.waitForFunction(() => window.requests.length > 0);
  await page.evaluate(() => (window.answers = {}));
  await rows.nth(2).waitFor();
  await unmount();

  await mount({ answers: { enrollments: 503 } });
  const listAlert = page.getByRole("alert").filter({ hasText: "cloud_pending_list_failed" });
  await listAlert.waitFor();
  await page.evaluate(() => (window.answers = {}));
  await page.getByRole("button", { name: "retry" }).click();
  await rows.nth(2).waitFor();
  assert.equal(await listAlert.count(), 0);
  // The rows stay while a refresh fails, and the failure shows.
  await page.evaluate(() => (window.held = ["enrollments"]));
  await page.clock.runFor(20_000);
  await listAlert.getByText("cloud_enroll_no_answer").waitFor();
  assert.equal(await rows.count(), 3);
  await unmount();

  // A claim without an answer holds up neither the rest of the selection nor the list.
  await mount();
  await rows.nth(2).waitFor();
  for (const code of ["BKRT-MQXZ", "HTNW-CZPD", "QVSL-RGHN"]) await check(code).check();
  await page.evaluate(() => (window.held = ["HTNW-CZPD"]));
  await approveSelected.click();
  await row("BKRT-MQXZ").waitFor({ state: "detached" });
  await page.clock.runFor(16_000);
  await status.getByText("cloud_pending_approved BKRT-MQXZ, QVSL-RGHN").waitFor();
  await status.getByText("cloud_pending_failed HTNW-CZPD").waitFor();
  await row("HTNW-CZPD").getByRole("alert").getByText("cloud_enroll_no_answer").waitFor();
  assert.equal(await approve("HTNW-CZPD").isEnabled(), true, "the row can be tried again");
  assert.equal(await check("HTNW-CZPD").isChecked(), true);
  await unmount();

  // An image that cannot be had: a placeholder, no time of a picture, nothing to enlarge.
  await mount({ answers: { screen: 404 } });
  await row("BKRT-MQXZ").getByText("cloud_enroll_screen_unavailable").waitFor();
  assert.equal(await row("BKRT-MQXZ").getByText("cloud_enroll_screen_at").count(), 0);
  assert.equal(await page.getByRole("button", { name: /cloud_pending_enlarge/ }).count(), 0);
  await unmount();

  // A device that expires under an approval: the reason outlives its row, and
  // the focus stays in the section.
  await mount({ refused: { "HTNW-CZPD": 404 } });
  await rows.nth(2).waitFor();
  await approve("HTNW-CZPD").click();
  await row("HTNW-CZPD").getByRole("alert").getByText("cloud_enroll_invalid").waitFor();
  assert.equal(await status.textContent(), "", "a row that is listed shows its own reason");
  await page.evaluate(
    () => (window.pending = window.pending.filter(one => one.userCode !== "HTNW-CZPD")),
  );
  await row("HTNW-CZPD").waitFor({ state: "detached", timeout: 10_000 });
  await status.getByText("HTNW-CZPD cloud_enroll_invalid").waitFor();
  assert.equal(
    await title.evaluate(
      heading =>
        document.activeElement !== document.body && document.activeElement.contains(heading),
    ),
    true,
    "the focus of a row that left goes to the section",
  );
  await unmount();

  // Nothing is asked, and no answer is used, after the page is left.
  await mount();
  await rows.nth(2).waitFor();
  await page.evaluate(() => ((window.requests = []), (window.held = ["enrollments"])));
  await page.clock.runFor(5_000);
  await unmount();
  await page.evaluate(() => window.release());
  await page.clock.runFor(20_000);
  assert.equal(await listed(), 1);

  console.log("Pending devices: list, preview, approve, reject, approve selected, refresh: OK");
} finally {
  await browser.close();
}
