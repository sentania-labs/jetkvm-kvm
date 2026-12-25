import { useCallback, useEffect, useRef, useState } from "react";
import { useInterval } from "usehooks-ts";

import api from "@/api";
import notifications from "@/notifications";
import { DEVICE_API } from "@/ui.config";
import { countdown, secondsLeft } from "@/utils/cloudEnrollment";
import { Button } from "@components/Button";
import LoadingSpinner from "@components/LoadingSpinner";
import { SettingsSection } from "@components/SettingsSection";
import { JsonRpcResponse, useJsonRpc } from "@hooks/useJsonRpc";
import { m } from "@localizations/messages.js";

// A pairing is started from a cloud, so the page has to ask for it.
const pollMs = 3000;
const replyMs = 10_000;
const methodNotFound = -32601;

// What getCloudPairingState answers. A pairing that a password proved has no code.
export interface CloudPairingState {
  status: "idle" | "pending";
  code?: string;
  askedBy?: string;
  expiresAt?: string;
}

// The pairing that a cloud started with this device, while one is pending.
export function CloudPairing({
  onPending,
  onEnded,
}: {
  onPending: (pending: boolean) => void;
  // A pairing that was pending is not any more.
  onEnded: () => void;
}) {
  const { send } = useJsonRpc();
  const [state, setState] = useState<CloudPairingState | null>(null);
  const [supported, setSupported] = useState(true);
  // Said by an answer. A poll can fire before the render that stops the polling.
  const gone = useRef(false);
  const [cancelling, setCancelling] = useState(false);
  const [now, setNow] = useState(() => Date.now());
  // The state request whose answer is awaited. Emptied to drop that answer.
  const asking = useRef<object | null>(null);
  const wasPending = useRef(false);

  const pending = state?.status === "pending";

  const refresh = useCallback(() => {
    if (asking.current || gone.current) return;
    const asked = {};
    asking.current = asked;
    void send(
      "getCloudPairingState",
      {},
      (resp: JsonRpcResponse) => {
        if (asking.current !== asked) return;
        asking.current = null;
        if ("error" in resp) {
          if (resp.error.code === methodNotFound) {
            gone.current = true;
            setSupported(false);
          }
          return;
        }
        setNow(Date.now());
        setState(resp.result as CloudPairingState);
      },
      { timeoutMs: replyMs },
    ).then(sent => {
      if (!sent && asking.current === asked) asking.current = null;
    });
  }, [send]);

  useEffect(() => {
    // A reply on a channel that was replaced never comes.
    asking.current = null;
    refresh();
    return () => {
      asking.current = null;
    };
  }, [refresh]);
  useInterval(refresh, supported ? pollMs : null);
  useInterval(() => setNow(Date.now()), pending ? 1000 : null);

  useEffect(() => {
    onPending(pending);
    if (wasPending.current && !pending) onEnded();
    wasPending.current = pending;
  }, [pending, onPending, onEnded]);

  const cancel = () => {
    setCancelling(true);
    void send(
      "cancelCloudPairing",
      {},
      (resp: JsonRpcResponse) => {
        setCancelling(false);
        if ("error" in resp) {
          notifications.error(resp.error.data || resp.error.message || m.unknown_error());
          return;
        }
        // An answer that was asked for before this is from before it.
        asking.current = null;
        refresh();
      },
      { timeoutMs: replyMs },
    ).then(sent => sent || setCancelling(false));
  };

  return <PairingCard state={state} now={now} cancelling={cancelling} onCancel={cancel} />;
}

// The same for the setup page. A device that is not set up has no session and so no
// RPC: it answers these two routes, and only until it is set up.
const local = `${DEVICE_API}/cloud/pairing/local`;

export function SetupCloudPairing({ onEnded }: { onEnded: () => void }) {
  const [state, setState] = useState<CloudPairingState | null>(null);
  const [supported, setSupported] = useState(true);
  // Said by an answer. A poll can fire before the render that stops the polling.
  const gone = useRef(false);
  const [cancelling, setCancelling] = useState(false);
  const [now, setNow] = useState(() => Date.now());
  const asking = useRef(false);
  const wasPending = useRef(false);
  const pending = state?.status === "pending";

  const refresh = useCallback(async () => {
    if (asking.current || gone.current) return;
    asking.current = true;
    try {
      const res = await api.GET(local, { signal: AbortSignal.timeout(replyMs) });
      // Firmware without the route answers with a 404, or with the page itself.
      const answer = res.ok ? ((await res.json().catch(() => null)) as CloudPairingState) : null;
      if (answer?.status === "pending" || answer?.status === "idle") {
        setNow(Date.now());
        setState(answer);
      } else if (res.status < 500) {
        // The device is set up now, or never had the route.
        gone.current = true;
        setSupported(false);
        setState(null);
      }
    } catch (e) {
      console.error(e);
    } finally {
      asking.current = false;
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);
  useInterval(refresh, supported ? pollMs : null);
  useInterval(() => setNow(Date.now()), pending ? 1000 : null);

  useEffect(() => {
    if (wasPending.current && !pending) onEnded();
    wasPending.current = pending;
  }, [pending, onEnded]);

  const cancel = async () => {
    setCancelling(true);
    try {
      const res = await api.POST(`${local}/cancel`, {}, { signal: AbortSignal.timeout(replyMs) });
      if (!res.ok) notifications.error(res.statusText || m.unknown_error());
      await refresh();
    } catch (e) {
      console.error(e);
      notifications.error(m.unknown_error());
    } finally {
      setCancelling(false);
    }
  };

  return <PairingCard state={state} now={now} cancelling={cancelling} onCancel={cancel} />;
}

// The code, who asked, the time left and Cancel.
function PairingCard({
  state,
  now,
  cancelling,
  onCancel,
}: {
  state: CloudPairingState | null;
  now: number;
  cancelling: boolean;
  onCancel: () => void;
}) {
  return (
    <div aria-live="polite" data-testid="cloud-pairing-state" className="empty:hidden">
      {state?.status === "pending" && (
        <SettingsSection>
          <div className="grid justify-items-center gap-3 px-4 py-5 text-center">
            <h2 className="text-sm leading-5 font-medium text-ink">{m.access_pairing_title()}</h2>
            {state.code && (
              <>
                <p
                  data-testid="cloud-pairing-code"
                  className="w-full rounded-xl bg-control px-2 py-4 font-mono text-[32px] leading-tight font-semibold tracking-[0.12em] text-ink ring-1 ring-line-strong select-all ring-inset sm:text-[44px]"
                >
                  {state.code}
                </p>
                <p className="text-[12.5px] leading-[18px] text-ink-subtle">
                  {m.access_pairing_instructions()}
                </p>
              </>
            )}
            {state.askedBy && (
              <p className="text-[12.5px] leading-[18px] text-ink-subtle">
                {m.access_pairing_asked_by({ address: state.askedBy })}
              </p>
            )}
            <p className="text-[12.5px] leading-[18px] text-ink-subtle">
              <LoadingSpinner className="mr-1.5 inline size-3 align-[-1px] text-ink-subtle" />
              {state.code ? m.access_pairing_waiting() : m.access_pairing_adding()}{" "}
              {state.expiresAt && (
                // Not announced: it changes every second.
                <span role="timer" aria-live="off" className="tabular-nums">
                  {m.access_enroll_expires_in({
                    time: countdown(secondsLeft(state.expiresAt, now)),
                  })}
                </span>
              )}
            </p>
            <Button
              size="SM"
              theme="light"
              text={m.cancel()}
              loading={cancelling}
              onClick={onCancel}
            />
          </div>
        </SettingsSection>
      )}
    </div>
  );
}
