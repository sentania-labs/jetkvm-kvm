import assert from "node:assert/strict";
import { statSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { chromium } from "playwright";
import { rolldown } from "rolldown";

const src = fileURLToPath(new URL("../src/", import.meta.url));
const entry = fileURLToPath(new URL("./add-by-address-entry.ts", import.meta.url));
const aliases = { "@components/": "components/", "@/": "" };
const mocks = { "@localizations/messages.js": "\0messages" };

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
      name: "add-by-address-test-env",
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
        if (id === entry)
          return `
        import { createElement, useState } from "react";
        import { createRoot } from "react-dom/client";
        import { flushSync } from "react-dom";
        import { createMemoryRouter, RouterProvider } from "react-router";
        import { AddByAddress, useByAddress } from "../src/components/AddByAddress";
        import * as addressList from "../src/utils/addressList";
        import * as pairing from "../src/utils/pairing";
        window.lib = { ...addressList, ...pairing };
        function Page() {
          const [open, setOpen] = useState(true);
          const byAddress = useByAddress();
          window.setOpen = value => flushSync(() => setOpen(value));
          return createElement("div", null,
            byAddress && createElement("button", { id: "by-address" }, "by address"),
            createElement(AddByAddress, {
              open,
              onClose: () => setOpen(false),
              onAdded: () => window.added++,
            }));
        }
        let root = null;
        window.mount = () => {
          root?.unmount();
          root = createRoot(document.getElementById("root"));
          const router = createMemoryRouter([{ path: "*", element: createElement(Page) }]);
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
  // A real origin, so that the storage can be looked at.
  await page.route("https://app.test/**", route =>
    route.fulfill({ contentType: "text/html", body: '<div id="root"></div>' }),
  );
  await page.goto("https://app.test/devices");
  await page.addScriptTag({ content: output[0].code });

  // The address parser, in every form.
  const parse = text => page.evaluate(text => window.lib.parseAddresses(text), text);
  const list = async text => (await parse(text)).addresses;
  assert.deepEqual(await list("10.0.0.5"), ["10.0.0.5"]);
  assert.deepEqual(await list("10.0.0.5, 10.0.0.9;10.0.0.7\n10.0.0.5"), [
    "10.0.0.5",
    "10.0.0.7",
    "10.0.0.9",
  ]);
  assert.deepEqual(await list("10.0.0.10-12"), ["10.0.0.10", "10.0.0.11", "10.0.0.12"]);
  assert.deepEqual(await list("10.0.0.10 – 12"), await list("10.0.0.10-12"));
  assert.deepEqual(await list("10.0.0.254-10.0.1.1"), [
    "10.0.0.254",
    "10.0.0.255",
    "10.0.1.0",
    "10.0.1.1",
  ]);
  assert.deepEqual(await list("10.0.0.6/30"), ["10.0.0.4", "10.0.0.5", "10.0.0.6", "10.0.0.7"]);
  assert.equal((await parse("10.0.0.0/24")).count, 256);
  assert.equal((await list("10.0.0.0/24")).length, 256);
  assert.equal((await list("10.0.0.0-200, 10.0.0.100-255")).length, 256, "overlaps count once");
  assert.deepEqual(await parse("10.0.0.0/24, 10.0.1.0"), { count: 257, addresses: [] });
  assert.deepEqual(await parse("0.0.0.0/0"), { count: 2 ** 32, addresses: [] });
  assert.deepEqual(await list("255.255.255.255"), ["255.255.255.255"]);
  assert.equal((await parse("  ")).count, 0);
  for (const bad of [
    "kvm.example.com",
    "10.0.0",
    "10.0.0.256",
    "10.0.0.010",
    "10.0.0.5-3",
    "10.0.0.5-256",
    "10.0.0.0/33",
    "10.0.0.1-2-3",
  ])
    assert.deepEqual(await parse(`10.0.0.1, ${bad}`), { invalid: bad }, bad);

  // The row state machine.
  const machine = await page.evaluate(() => {
    const { rowsFromProbe, step, problemOf, newPasswordProblem, hasSharedPassword } = window.lib;
    const answer = (address, more) => ({ address, reachable: true, supported: true, ...more });
    const probed = rowsFromProbe(
      ["a", "b", "c", "d", "e", "f", "g", "h", "i"],
      [
        answer("a", { authMode: "noPassword" }),
        answer("b", { authMode: "password" }),
        answer("c", { authMode: "" }),
        answer("d", { reason: "adopted" }),
        answer("e", { reason: "pending" }),
        answer("f", { reason: "unsupported" }),
        answer("g", { reason: "not_allowed" }),
        answer("h", { reason: "unreachable" }),
      ],
    );
    const at = 1_000_000;
    const run = (row, ...events) => events.reduce(step, row);
    const code = run(
      { address: "a", kind: "code", phase: "idle" },
      { type: "ask" },
      { type: "code", pairingId: "p", expiresAt: new Date(at + 600_000).toISOString(), now: at },
    );
    const wrong = [{ type: "queue" }, { type: "send" }, { type: "failed", problem: "wrong_code" }];
    const password = { address: "b", kind: "password", phase: "idle" };
    const failing = (row, problem) =>
      run(row, { type: "queue" }, { type: "send" }, { type: "failed", problem, now: at });
    const problems = [
      "adopted",
      "pending",
      "unsupported",
      "not_allowed",
      "invalid",
      "rate_limited",
      "busy",
      "unreachable",
      "cloud_unreachable",
      "cloud_tls",
      "claim_failed",
      "timeout",
      "failed",
    ];
    return {
      probed,
      code,
      once: run(code, ...wrong),
      four: run(code, ...wrong, ...wrong, ...wrong, ...wrong),
      five: run(code, ...wrong, ...wrong, ...wrong, ...wrong, ...wrong),
      early: run(code, { type: "tick", now: at + 30_000 }),
      expired: run(code, { type: "tick", now: at + 600_000 }),
      expiredWhileAdding: run(
        code,
        { type: "queue" },
        { type: "send" },
        { type: "tick", now: at + 700_000 },
      ),
      added: run(code, { type: "queue" }, { type: "send" }, { type: "added", name: "rack" }),
      passwordMode: run(code, { type: "passwordMode" }),
      withCode: problems.map(problem => failing(code, problem)),
      withPassword: ["wrong_password", ...problems].map(problem => failing(password, problem)),
      startLimited: run(
        { address: "a", kind: "code", phase: "idle" },
        { type: "ask" },
        { type: "startFailed", problem: "rate_limited", now: at },
      ),
      mapped: [
        problemOf(403, "wrong_proof", "code"),
        problemOf(403, "wrong_proof", "password"),
        problemOf(403, "not_allowed"),
        problemOf(429, undefined),
        problemOf(429, "busy"),
        problemOf(502, "cloud_tls"),
        problemOf(504, "timeout"),
        problemOf(422, undefined),
        problemOf(500, "constructor"),
      ],
      newPassword: [
        newPasswordProblem("", ""),
        newPasswordProblem("1234567", "1234567"),
        newPasswordProblem("12345678", "12345679"),
        newPasswordProblem("12345678", "12345678"),
        newPasswordProblem("é".repeat(37), "é".repeat(37)),
        newPasswordProblem("", "x"),
      ],
      shared: [
        hasSharedPassword([password]),
        hasSharedPassword([password, password]),
        hasSharedPassword([code]),
      ],
    };
  });
  assert.deepEqual(
    machine.probed.rows.map(row => row.kind),
    ["code", "password", "new", "adopted", "pending", "unsupported", "not_allowed"],
  );
  assert.deepEqual(machine.probed.silent, ["h", "i"]);
  assert.equal(machine.code.phase, "code");
  assert.equal(machine.once.pairing.attemptsLeft, 4);
  assert.equal(machine.four.pairing.attemptsLeft, 1);
  assert.equal(machine.five.problem, "codes_used_up");
  assert.equal(machine.five.pairing, undefined);
  assert.ok(machine.five.startAfter, "the wait between two codes still counts");
  assert.equal(machine.early.phase, "code");
  assert.equal(machine.early.startAfter, undefined);
  assert.equal(machine.expired.problem, "code_expired");
  assert.equal(machine.expiredWhileAdding.phase, "adding");
  assert.deepEqual(machine.added, {
    address: "a",
    kind: "code",
    phase: "added",
    addedName: "rack",
  });
  assert.equal(machine.passwordMode.kind, "password");
  const final = ["adopted", "pending", "unsupported", "not_allowed"];
  for (const row of machine.withCode) {
    if (final.includes(row.kind)) assert.equal(row.pairing, undefined);
    else assert.equal(row.phase, "code", `${row.problem} keeps the code`);
  }
  for (const row of machine.withPassword) {
    assert.equal(row.phase, "idle", "a password can be tried again");
    assert.equal(final.includes(row.kind) || row.kind === "password", true);
  }
  assert.ok(machine.startLimited.startAfter);
  assert.deepEqual(machine.mapped, [
    "wrong_code",
    "wrong_password",
    "not_allowed",
    "rate_limited",
    "busy",
    "cloud_tls",
    "timeout",
    "invalid",
    "failed",
  ]);
  assert.deepEqual(machine.newPassword, [null, "short", "mismatch", null, "long", "short"]);
  assert.deepEqual(machine.shared, [false, true, false]);

  // The fake cloud. window.kvms says what each address is; window.answers queues
  // answers for complete; window.hold keeps them until window.release.
  async function mount(kvms, { settings = { byAddress: true } } = {}) {
    await page.evaluate(
      ({ kvms, settings }) => {
        window.requests = [];
        window.added = 0;
        window.kvms = kvms;
        window.answers = [];
        window.hold = false;
        window.holdProbe = false;
        window.probeFails = false;
        window.held = [];
        window.aborted = 0;
        window.release = count => window.held.splice(0, count ?? Infinity).forEach(go => go());
        const json = (body, status = 200) => new Response(JSON.stringify(body), { status });
        const answer = (route, body) => {
          if (route === "settings") return json(settings);
          if (route === "probe" && window.probeFails) return json({}, 500);
          if (route === "probe")
            return json(
              body.addresses.map(address => {
                const kind = window.kvms[address];
                if (kind === undefined) return { address, reason: "unreachable" };
                if (kind === "adopted") return { address, reason: "adopted" };
                return { address, reachable: true, supported: true, authMode: kind };
              }),
            );
          if (route === "pairings") {
            if (window.kvms[body.address] === "password") return json({ mode: "password" });
            const expiresAt = new Date(Date.now() + 600_000).toISOString();
            return json({ pairingId: "p1", mode: "code", expiresAt }, 201);
          }
          const next = window.answers.shift();
          if (next) return json({ error: next[1] }, next[0]);
          return json({ deviceId: "id-" + body.address, name: body.name ?? null });
        };
        window.fetch = (url, options = {}) =>
          new Promise((resolve, reject) => {
            const route = new URL(url).pathname.split("/").pop();
            const body = options.body ? JSON.parse(options.body) : undefined;
            window.requests.push([route, body]);
            options.signal?.addEventListener("abort", () => {
              window.aborted++;
              reject(new DOMException("aborted", "AbortError"));
            });
            const go = () => resolve(answer(route, body));
            if ((window.hold && route === "complete") || (window.holdProbe && route === "probe"))
              window.held.push(go);
            else go();
          });
        window.mount();
      },
      { kvms, settings },
    );
  }

  const addresses = page.getByRole("textbox", { name: "cloud_address_label" });
  const find = async text => {
    await addresses.fill(text);
    await page.getByRole("button", { name: "cloud_address_find" }).click();
  };
  const row = address => page.locator(`li[data-address="${address}"]`);
  const sent = route =>
    page.evaluate(
      route => window.requests.filter(([name]) => name === route).map(([, body]) => body),
      route,
    );
  const see = async (locator, text) => {
    await locator.filter({ hasText: text }).first().waitFor({ timeout: 5000 });
  };
  const sharedField = page.getByLabel("cloud_address_shared_label");
  const add = address => row(address).getByRole("button", { name: /cloud_address_row_add/ });

  // Each fix of a review has its own check, and all of them run.
  const failures = [];
  const check = async (name, run) => {
    try {
      await run();
    } catch (error) {
      failures.push(`${name}: ${error.message.split("\n")[0]}`);
    }
  };

  const bulk = page.getByRole("button", { name: /cloud_address_add_(all|with)/ });
  const passwordOf = address =>
    row(address).getByLabel(new RegExp(`cloud_address_password_(of|different) ${address}`));
  const answerNext = (...answers) => page.evaluate(answers => (window.answers = answers), answers);

  await check("shared password waits for the whole search and names its KVMs", async () => {
    await mount({ "10.0.0.1": "password", "10.0.0.2": "password", "10.0.0.35": "password" });
    await page.evaluate(() => (window.holdProbe = true));
    await find("10.0.0.1-40");
    await page.waitForFunction(() => window.held.length === 1);
    await page.evaluate(() => window.release());
    await row("10.0.0.2").waitFor();
    assert.equal(await sharedField.count(), 0, "offered while rows can still appear");
    await page.waitForFunction(() => window.held.length === 1);
    await page.evaluate(() => window.release());
    await row("10.0.0.35").waitFor();
    await see(page.locator("label"), "cloud_address_shared_label_other 3");
    await see(row("10.0.0.2"), "cloud_address_shared_password");
    await page.getByRole("checkbox", { name: "cloud_address_include 10.0.0.2" }).uncheck();
    await see(row("10.0.0.2"), "cloud_address_left_out");
    await sharedField.fill("for-two");
    assert.equal(await bulk.textContent(), "cloud_address_add_with_other 2");
    assert.equal(await add("10.0.0.2").isDisabled(), true, "a row left out has no password");
    await sharedField.press("Enter");
    await see(row("10.0.0.35"), "cloud_address_added");
    assert.deepEqual(
      (await sent("complete")).map(body => body.address),
      ["10.0.0.1", "10.0.0.35"],
    );
  });

  await check("a search that fails part way offers the shared password at its end", async () => {
    await mount({ "10.0.0.1": "password", "10.0.0.2": "password" });
    await page.evaluate(() => (window.holdProbe = true));
    await find("10.0.0.1-40");
    await page.waitForFunction(() => window.held.length === 1);
    await page.evaluate(() => window.release());
    await page.waitForFunction(() => window.held.length === 1);
    await page.evaluate(() => (window.probeFails = true));
    await page.evaluate(() => window.release());
    await sharedField.waitFor({ timeout: 5000 });
  });

  await check("a KVM that turns out to have a password does not get the typed one", async () => {
    await mount({ "10.0.0.1": "password", "10.0.0.2": "password", "10.0.0.3": "noPassword" });
    await find("10.0.0.1-3");
    await row("10.0.0.3").waitFor();
    await sharedField.fill("for-two");
    await page.evaluate(() => (window.kvms["10.0.0.3"] = "password"));
    await row("10.0.0.3")
      .getByRole("button", { name: /cloud_address_show_code/ })
      .click();
    await passwordOf("10.0.0.3").waitFor({ timeout: 5000 });
    assert.equal(await sharedField.inputValue(), "");
  });

  await check("a secret without a use is dropped", async () => {
    await mount({
      "10.0.0.1": "password",
      "10.0.0.2": "password",
      "10.0.0.3": "noPassword",
      "10.0.0.4": "noPassword",
    });
    await find("10.0.0.1-4");
    await row("10.0.0.4").waitFor();
    await sharedField.fill("for-two");
    await answerNext([409, "adopted"], [409, "adopted"]);
    await bulk.click();
    await see(row("10.0.0.2"), "cloud_address_why_adopted");
    await page.evaluate(() => {
      window.kvms["10.0.0.3"] = window.kvms["10.0.0.4"] = "password";
    });
    for (const address of ["10.0.0.3", "10.0.0.4"]) {
      await row(address)
        .getByRole("button", { name: /cloud_address_show_code/ })
        .click();
      await passwordOf(address).waitFor({ timeout: 5000 });
    }
    assert.equal(await sharedField.inputValue(), "");
    const usable = await page.evaluate(() =>
      [
        { kind: "adopted", phase: "idle" },
        { kind: "password", phase: "added" },
        { kind: "code", phase: "idle" },
      ].map(window.lib.usableSecrets),
    );
    assert.deepEqual(usable, Array(3).fill({ password: false, code: false }));
  });

  await check("IPv6 addresses are taken, ranges of them are not", async () => {
    assert.deepEqual(await list("[2001:DB8::0001], fd00::2\n2001:db8::1 10.0.0.1"), [
      "10.0.0.1",
      "2001:db8::1",
      "fd00::2",
    ]);
    for (const range of ["fd00::1-5", "fd00::/120", "[fd00::1]-[fd00::2]"])
      assert.equal((await parse(range)).ipv6Range, true, range);
    for (const bad of ["fe80::1%eth0", "[fd00::1", "fd00:::1", "fd00::g"])
      assert.deepEqual(await parse(bad), { invalid: bad }, bad);
    await mount({ "fd00::2": "noPassword" });
    await find("[fd00::2]");
    await row("fd00::2").waitFor({ timeout: 5000 });
    assert.deepEqual((await sent("probe"))[0], { addresses: ["fd00::2"] });
    await find("fd00::/64");
    await see(page.getByRole("alert"), "cloud_address_ipv6_range");
  });

  await check("a pending refusal drops the proof", async () => {
    await mount({ "10.0.0.1": "noPassword", "10.0.0.2": "password" });
    await find("10.0.0.1-2");
    await row("10.0.0.1")
      .getByRole("button", { name: /cloud_address_show_code/ })
      .click();
    const code = row("10.0.0.1").getByLabel("cloud_address_code_for 10.0.0.1");
    await code.fill("BKRT-MQXZ");
    await answerNext([409, "pending"], [409, "pending"]);
    await code.press("Enter");
    await see(row("10.0.0.1"), "cloud_address_why_pending");
    await passwordOf("10.0.0.2").fill("x");
    await add("10.0.0.2").click();
    await see(row("10.0.0.2"), "cloud_address_why_pending");
    for (const address of ["10.0.0.1", "10.0.0.2"]) {
      assert.equal(await add(address).count(), 0, address);
      assert.equal(await row(address).locator("input").count(), 0, address);
    }
  });

  await check("Enter waits for the running search", async () => {
    await mount({});
    await page.evaluate(() => (window.holdProbe = true));
    await find("10.0.0.1");
    await addresses.press("Enter");
    await page.clock.runFor(100);
    assert.equal((await sent("probe")).length, 1);
  });

  await check("each Add button names its address", async () => {
    await mount({ "10.0.0.1": "password", "10.0.0.2": "noPassword" });
    await find("10.0.0.1-2");
    await row("10.0.0.2")
      .getByRole("button", { name: /cloud_address_show_code/ })
      .click();
    for (const address of ["10.0.0.1", "10.0.0.2"])
      await page
        .getByRole("button", { name: `cloud_address_row_add_of ${address}`, exact: true })
        .waitFor({ timeout: 5000 });
  });
  assert.deepEqual(failures, []);

  // The button shows only when the cloud says that it takes addresses.
  await mount({});
  await page.locator("#by-address").waitFor();
  for (const settings of [{}, { byAddress: false }, { pendingList: true }]) {
    await mount({}, { settings });
    await page.waitForFunction(() => window.requests.length > 0);
    assert.equal(await page.locator("#by-address").count(), 0);
  }

  // Bad input and too many addresses send nothing.
  await mount({});
  await find("kvm.local");
  await see(page.getByRole("alert"), "cloud_address_invalid kvm.local");
  await find("10.0.0.0/23");
  await see(page.getByRole("alert"), "cloud_address_too_many 512 256");
  assert.deepEqual(await sent("probe"), []);
  // Enter searches.
  await addresses.fill("10.0.0.1");
  await addresses.press("Enter");
  await see(page.locator("details summary"), "cloud_address_silent_one");

  // A large range goes in parts, one after the other, and the table fills.
  await mount({ "10.0.0.1": "password", "10.0.0.70": "password" });
  await page.evaluate(() => (window.holdProbe = true));
  await find("10.0.0.1-80");
  await page.waitForFunction(() => window.held.length === 1);
  await page.evaluate(() => window.release());
  await row("10.0.0.1").waitFor();
  assert.equal(await sharedField.count(), 0, "one password row so far");
  await page.waitForFunction(() => window.held.length === 1);
  await page.evaluate(() => window.release());
  await page.waitForFunction(() => window.held.length === 1);
  await page.evaluate(() => window.release());
  await row("10.0.0.70").waitFor();
  assert.equal(await sharedField.count(), 1);
  assert.deepEqual(
    (await sent("probe")).map(body => body.addresses.length),
    [32, 32, 16],
  );
  await see(page.locator("details summary"), "cloud_address_silent_other 78");

  // One KVM with a password: the field and Add are on its row, with no shared one.
  await mount({ "10.0.0.1": "password", "10.0.0.2": "adopted" });
  await find("10.0.0.1-2");
  await see(row("10.0.0.2"), "cloud_address_why_adopted");
  assert.equal(await sharedField.count(), 0);
  const own = row("10.0.0.1").getByLabel("cloud_address_password_of 10.0.0.1");
  assert.equal(await own.getAttribute("autocomplete"), "one-time-code");
  assert.equal(await add("10.0.0.1").isDisabled(), true);
  await own.fill("secret-one");
  await page.evaluate(() => (window.answers = [[403, "wrong_proof"]]));
  await own.press("Enter");
  await see(row("10.0.0.1").getByRole("alert"), "cloud_address_wrong_password");
  await add("10.0.0.1").click();
  await see(row("10.0.0.1"), "cloud_address_added");
  assert.deepEqual((await sent("complete"))[1], { address: "10.0.0.1", password: "secret-one" });
  assert.equal(await page.evaluate(() => window.added), 1);

  // Two or more: one field for all, which a row's own field overrides. At most four at a
  // time, and a busy cloud is asked again.
  const rack = Object.fromEntries(
    Array.from({ length: 6 }, (_, host) => [`10.0.0.${host + 1}`, "password"]),
  );
  await mount(rack);
  await find("10.0.0.1-6");
  await row("10.0.0.6").waitFor();
  await sharedField.fill("for-all");
  await row("10.0.0.3").getByLabel("cloud_address_password_different 10.0.0.3").fill("its-own");
  await page.evaluate(() => (window.hold = true));
  await page.getByRole("button", { name: /cloud_address_add_with/ }).click();
  await page.waitForFunction(() => window.held.length === 4);
  await see(row("10.0.0.6"), "cloud_address_waiting");
  assert.equal((await sent("complete")).length, 4);
  await page.evaluate(() => {
    window.hold = false;
    window.answers = [[429, "busy"]];
    window.release();
  });
  await page.clock.runFor(1500);
  for (const address of Object.keys(rack)) await see(row(address), "cloud_address_added");
  const proofs = await sent("complete");
  assert.equal(proofs.length, 7);
  assert.equal(proofs.filter(body => body.password === "its-own").length, 1);
  assert.equal(proofs.find(body => body.address === "10.0.0.3").password, "its-own");
  assert.equal(await sharedField.inputValue(), "", "no row needs it any more");
  await see(page.getByRole("status"), "cloud_address_summary_added 6");

  // A code: wrong ones count down, the fifth ends it, and the next waits 30 s.
  await mount({ "10.0.0.1": "noPassword" });
  await find("10.0.0.1");
  const showCode = row("10.0.0.1").getByRole("button", { name: /cloud_address_show_code/ });
  await showCode.press("Enter");
  const code = row("10.0.0.1").getByLabel("cloud_address_code_for 10.0.0.1");
  await code.waitFor();
  assert.equal(await code.evaluate(input => input === document.activeElement), true);
  await page.evaluate(() => (window.answers = Array(5).fill([403, "wrong_proof"])));
  for (let left = 4; left >= 1; left--) {
    await code.fill("bcdf ghjk");
    await code.press("Enter");
    await see(
      row("10.0.0.1").getByRole("alert"),
      left === 1 ? "cloud_address_wrong_code_one" : `cloud_address_wrong_code_other ${left}`,
    );
  }
  assert.equal((await sent("complete"))[0].code, "BCDF-GHJK");
  await code.press("Enter");
  await see(row("10.0.0.1").getByRole("alert"), "cloud_address_codes_used");
  assert.equal(await showCode.isDisabled(), true);
  await page.clock.runFor(31_000);
  await see(showCode, "cloud_address_show_code");
  assert.equal(await showCode.isDisabled(), false);

  // A code expires at the time the KVM gave. A timed-out add keeps it for another try.
  await showCode.click();
  await code.waitFor();
  await code.fill("BKRT-MQXZ");
  await page.evaluate(() => (window.answers = [[504, "timeout"]]));
  await code.press("Enter");
  await see(row("10.0.0.1").getByRole("alert"), "cloud_address_timeout");
  await page.evaluate(() => (window.hold = true));
  await code.press("Enter");
  await page.waitForFunction(() => window.held.length === 1);
  await page.clock.runFor(46_000);
  await see(row("10.0.0.1").getByRole("alert"), "cloud_address_timeout");
  await page.clock.runFor(600_000);
  await see(row("10.0.0.1").getByRole("alert"), "cloud_address_code_expired");

  // Errors have one line each.
  for (const [status, error, text] of [
    [409, "pending", "why_pending"],
    [429, undefined, "rate_limited"],
    [502, "cloud_unreachable", "cloud_unreachable"],
    [502, "cloud_tls", "cloud_tls"],
    [502, "claim_failed", "claim_failed"],
    [502, "unreachable", "unreachable"],
    [409, "unsupported", "why_unsupported"],
  ]) {
    await mount({ "10.0.0.1": "password" });
    await find("10.0.0.1");
    await row("10.0.0.1").getByLabel("cloud_address_password_of 10.0.0.1").fill("x");
    await page.evaluate(answer => (window.answers = [answer]), [status, error]);
    await add("10.0.0.1").click();
    await see(row("10.0.0.1"), `cloud_address_${text}`);
  }

  // A new KVM, without and with a password to set.
  await mount({ "10.0.0.1": "", "10.0.0.2": "" });
  await find("10.0.0.1-2");
  const password = page.getByLabel("cloud_address_password", { exact: true });
  const repeat = page.getByLabel("cloud_address_repeat");
  const showFor = async address => {
    await row(address)
      .getByRole("button", { name: /cloud_address_show_code/ })
      .click();
    const field = row(address).getByLabel(`cloud_address_code_for ${address}`);
    await field.fill("BKRT-MQXZ");
    return field;
  };
  await (await showFor("10.0.0.1")).press("Enter");
  await see(row("10.0.0.1"), "cloud_address_added");
  assert.equal("setLocalPassword" in (await sent("complete"))[0], false);
  const second = await showFor("10.0.0.2");
  await password.fill("short");
  await second.press("Enter");
  await see(page.getByRole("status"), "cloud_address_password_short 8");
  await password.fill("long enough");
  await repeat.fill("not the same");
  await second.press("Enter");
  await see(page.getByRole("status"), "cloud_address_password_mismatch");
  assert.equal((await sent("complete")).length, 1, "nothing was sent with a bad password");
  await repeat.fill("long enough");
  await second.press("Enter");
  await see(row("10.0.0.2"), "cloud_address_added");
  assert.equal((await sent("complete"))[1].setLocalPassword, "long enough");

  // No password survives closing the panel, and nothing that waits is sent after it.
  const mixed = { ...rack, "10.0.0.7": "" };
  await mount(mixed);
  await find("10.0.0.1-7");
  await row("10.0.0.7").waitFor();
  await password.fill("new-secret-1");
  await repeat.fill("new-secret-1");
  await row("10.0.0.2").getByLabel("cloud_address_password_different 10.0.0.2").fill("own-secret");
  await sharedField.fill("shared-secret");
  await page.evaluate(() => (window.hold = true));
  await page.getByRole("button", { name: /cloud_address_add_with/ }).click();
  await page.waitForFunction(() => window.held.length === 4);
  await page.getByRole("button", { name: "close" }).click();
  assert.equal(await page.evaluate(() => window.aborted), 4);
  await page.evaluate(() => window.release());
  await page.clock.runFor(2000);
  assert.equal((await sent("complete")).length, 4, "the two that waited are not sent");
  const kept = await page.evaluate(() =>
    [
      JSON.stringify(localStorage),
      JSON.stringify(sessionStorage),
      location.href,
      document.getElementById("root").innerHTML,
    ].join(),
  );
  assert.ok(!/new-secret|own-secret|shared-secret/.test(kept), "a password was kept");
  await page.evaluate(() => {
    window.hold = false;
    window.setOpen(true);
  });
  assert.equal(await addresses.inputValue(), "");
  assert.equal(await page.locator("input[type=password]").count(), 0);
  await find("10.0.0.1-7");
  await row("10.0.0.7").waitFor();
  for (const value of await page
    .locator("input[type=password]")
    .evaluateAll(fields => fields.map(field => field.value)))
    assert.equal(value, "");
  // A new search forgets them too.
  await sharedField.fill("shared-secret");
  await find("10.0.0.1-7");
  await row("10.0.0.7").waitFor();
  assert.equal(await sharedField.inputValue(), "");

  assert.deepEqual(errors, []);
} finally {
  await browser.close();
}
