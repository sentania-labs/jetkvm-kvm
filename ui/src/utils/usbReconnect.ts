// The device answers a USB reconnect within about 15 seconds: up to 5 for the
// target computer to take the pull-up cycle, a controller rebind, and up to 5
// more. A reply that has not come by the deadline is not coming to this page.
export const usbReconnectDeadlineMs = 30_000;

// JSON-RPC error code of a reconnect that the device refused or that failed
// for a reason it can name. The reason is in the error's data field.
export const usbReconnectErrorCode = -32006;

const namedFailures = [
  "busy",
  "cooldown",
  "emulation_off",
  "medium_mounted",
  "shutting_down",
  "rebind_limit",
  "not_enumerated",
] as const;

// "no_reply" is the page's own: the request could not be sent, or the
// deadline passed without an answer.
export type UsbReconnectFailure = (typeof namedFailures)[number] | "no_reply";

export type UsbReconnectOutcome =
  | { ok: true }
  | { ok: false; failure: UsbReconnectFailure }
  // A failure without a name comes with the device's own text.
  | { ok: false; failure?: undefined; detail?: string };

interface RpcReply {
  result?: unknown;
  error?: { code: number; message?: string; data?: unknown };
}

export function usbReconnectOutcome(reply: RpcReply): UsbReconnectOutcome {
  const error = reply.error;
  if (!error) return { ok: true };
  if (error.code === usbReconnectErrorCode) {
    const failure = namedFailures.find(name => name === error.data);
    if (failure) return { ok: false, failure };
  }
  const detail = typeof error.data === "string" && error.data ? error.data : error.message;
  return { ok: false, detail };
}

interface Timers {
  set: (run: () => void, ms: number) => unknown;
  clear: (timer: unknown) => void;
}

// runUsbReconnect reports exactly one outcome: the device's reply, or
// "no_reply" when the request cannot be sent or the deadline passes first.
// The busy state of the button therefore always ends.
export function runUsbReconnect(
  send: (onReply: (reply: RpcReply) => void) => Promise<boolean> | boolean,
  onOutcome: (outcome: UsbReconnectOutcome) => void,
  timers: Timers = {
    set: (run, ms) => setTimeout(run, ms),
    clear: timer => clearTimeout(timer as ReturnType<typeof setTimeout>),
  },
  deadlineMs = usbReconnectDeadlineMs,
) {
  let done = false;
  let timer: unknown;
  const finish = (outcome: UsbReconnectOutcome) => {
    if (done) return;
    done = true;
    timers.clear(timer);
    onOutcome(outcome);
  };
  timer = timers.set(() => finish({ ok: false, failure: "no_reply" }), deadlineMs);
  void Promise.resolve()
    .then(() => send(reply => finish(usbReconnectOutcome(reply))))
    .then(
      sent => {
        if (!sent) finish({ ok: false, failure: "no_reply" });
      },
      () => finish({ ok: false, failure: "no_reply" }),
    );
}
