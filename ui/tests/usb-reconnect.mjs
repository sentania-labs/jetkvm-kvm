// The Reconnect USB button: its busy state always ends, and the reasons the
// device names are kept apart from failures it can only describe.
// Run from ui/: node tests/usb-reconnect.mjs
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";

const source = readFileSync(new URL("../src/utils/usbReconnect.ts", import.meta.url), "utf8");
const { runUsbReconnect, usbReconnectOutcome, usbReconnectDeadlineMs, usbReconnectErrorCode } =
  await import(
    `data:text/javascript;base64,${Buffer.from(stripTypeScriptTypes(source)).toString("base64")}`
  );

// A clock the test moves by hand: no test waits for a real deadline.
function fakeTimers() {
  const pending = new Map();
  let next = 1;
  return {
    set: (run, ms) => {
      pending.set(next, { run, ms });
      return next++;
    },
    clear: id => pending.delete(id),
    pending,
    fire: () => {
      for (const [id, { run }] of [...pending]) {
        pending.delete(id);
        run();
      }
    },
  };
}

const settle = () => new Promise(resolve => setImmediate(resolve));

async function run(send) {
  const timers = fakeTimers();
  const outcomes = [];
  runUsbReconnect(send, outcome => outcomes.push(outcome), timers);
  await settle();
  return { timers, outcomes };
}

{
  let reply;
  const { timers, outcomes } = await run(onReply => {
    reply = onReply;
    return true;
  });
  assert.deepEqual(outcomes, [], "the button stays busy while the device works");
  assert.deepEqual(
    [...timers.pending.values()].map(t => t.ms),
    [usbReconnectDeadlineMs],
    "a deadline runs while the button is busy",
  );

  // The data channel dropped: the reply never comes.
  timers.fire();
  assert.deepEqual(
    outcomes,
    [{ ok: false, failure: "no_reply" }],
    "the busy state ends on the deadline with a failure",
  );

  reply({ result: null });
  assert.equal(outcomes.length, 1, "a reply after the deadline changes nothing");
}

{
  const { timers, outcomes } = await run(onReply => {
    onReply({ result: null });
    return true;
  });
  assert.deepEqual(outcomes, [{ ok: true }]);
  assert.equal(timers.pending.size, 0, "the deadline is cleared by the reply");
}

{
  const { timers, outcomes } = await run(() => false);
  assert.deepEqual(
    outcomes,
    [{ ok: false, failure: "no_reply" }],
    "a request that cannot be sent fails visibly",
  );
  assert.equal(timers.pending.size, 0);
}

{
  const { outcomes } = await run(async () => {
    throw new Error("channel closed");
  });
  assert.deepEqual(outcomes, [{ ok: false, failure: "no_reply" }]);
}

for (const failure of [
  "busy",
  "cooldown",
  "emulation_off",
  "medium_mounted",
  "shutting_down",
  "rebind_limit",
  "not_enumerated",
]) {
  assert.deepEqual(
    usbReconnectOutcome({
      error: { code: usbReconnectErrorCode, message: "English text", data: failure },
    }),
    { ok: false, failure },
    `the device's reason "${failure}" is kept as a name, not as its English text`,
  );
}

assert.deepEqual(
  usbReconnectOutcome({
    error: { code: usbReconnectErrorCode, message: "Something new.", data: "a_new_reason" },
  }),
  { ok: false, detail: "a_new_reason" },
  "a reason this page does not know falls back to the device's text",
);
assert.deepEqual(
  usbReconnectOutcome({
    error: { code: -32603, message: "Internal error", data: "bind refused" },
  }),
  { ok: false, detail: "bind refused" },
);
assert.deepEqual(
  usbReconnectOutcome({ error: { code: -32603, message: "Internal error", data: "busy" } }),
  { ok: false, detail: "busy" },
  "only the reconnect error code carries reasons",
);

// The button follows the emulation setting. A controller that came unbound
// by itself is exactly what the button is for.
const component = readFileSync(
  new URL("../src/components/UsbEmulationSetting.tsx", import.meta.url),
  "utf8",
);
const button = component.slice(component.indexOf("m.usb_reconnect_button()"));
assert.match(button, /disabled=\{!emulationOn\}/, "the button follows the emulation setting");
assert.match(component, /send\("getUsbEmulationSetting"/);

console.log("usb reconnect: ok");
