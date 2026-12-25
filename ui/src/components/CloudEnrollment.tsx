import { useCallback, useEffect, useRef, useState } from "react";
import { useInterval } from "usehooks-ts";

import notifications from "@/notifications";
import {
  type CloudEnrollmentState,
  cloudHost,
  cloudWasReached,
  countdown,
  secondsLeft,
} from "@/utils/cloudEnrollment";
import { Button } from "@components/Button";
import { CheckboxWithLabel } from "@components/Checkbox";
import { FieldError } from "@components/InputField";
import LoadingSpinner from "@components/LoadingSpinner";
import { SettingsItem } from "@components/SettingsItem";
import { SettingsSection } from "@components/SettingsSection";
import { JsonRpcResponse, RPC_NO_REPLY, useJsonRpc } from "@hooks/useJsonRpc";
import { m } from "@localizations/messages.js";

const statePollMs = 2000;
// How long the device gets to answer. A start waits for the cloud, so it gets longer.
const replyMs = 10_000;
const startReplyMs = 30_000;
const methodNotFound = -32601;

// What went wrong on the way to the device or in its answer to a start.
type Problem = { unanswered: true } | { unanswered?: false; error?: string };

export function CloudEnrollment({
  cloudApiUrl,
  cloudAppUrl,
  savedApiUrl,
  savedAppUrl,
  onApproved,
  onActive,
  blocked,
  refreshOn,
}: {
  // The cloud on the page, which a new request goes to.
  cloudApiUrl: string;
  cloudAppUrl: string;
  // The cloud the device has saved, which a request that was already waiting went to.
  savedApiUrl: string;
  savedAppUrl: string;
  // Called until the page shows the device as adopted and this section leaves it.
  onApproved: () => void;
  // Says whether a request is being made, waits, or was approved.
  onActive?: (active: boolean) => void;
  // A cloud is pairing with the device, which takes no other request meanwhile.
  blocked?: boolean;
  // Changes when the device may hold an enrollment that this page did not ask for.
  refreshOn?: number;
}) {
  const { send } = useJsonRpc();
  // Null until the device answers. Stays null on firmware that cannot enroll.
  const [state, setState] = useState<CloudEnrollmentState | null>(null);
  const [supported, setSupported] = useState(true);
  const [starting, setStarting] = useState(false);
  const [cancelling, setCancelling] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);
  // The last state request got no usable answer.
  const [stateUnanswered, setStateUnanswered] = useState(false);
  const [sentTo, setSentTo] = useState<string | null>(null);
  const [sendScreen, setSendScreen] = useState(true);
  const [now, setNow] = useState(() => Date.now());
  const requestButton = useRef<HTMLButtonElement>(null);
  const pendingBlock = useRef<HTMLDivElement>(null);
  const focusAfter = useRef<"start" | "cancel" | null>(null);
  const mounted = useRef(false);
  // The state request whose answer is awaited. Emptied to drop that answer.
  const asking = useRef<object | null>(null);

  const status = state?.status;
  const pending = status === "pending";
  const approved = status === "approved";
  const active = starting || cancelling || pending || approved;

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  // Sends one request with a deadline. The answer is dropped once the page is left.
  const call = useCallback(
    (
      method: string,
      params: object,
      timeoutMs: number,
      answer: (reply: { result: unknown } | { failed: Problem; code?: number }) => void,
    ) => {
      const unanswered = { failed: { unanswered: true as const } };
      const settle: typeof answer = reply => {
        if (mounted.current) answer(reply);
      };
      void send(
        method,
        params,
        (resp: JsonRpcResponse) => {
          if (!("error" in resp)) return settle({ result: resp.result });
          if (resp.error.code === RPC_NO_REPLY) return settle(unanswered);
          settle({
            failed: { error: resp.error.data || resp.error.message },
            code: resp.error.code,
          });
        },
        { timeoutMs },
      ).then(sent => sent || settle(unanswered));
    },
    [send],
  );

  // One state request at a time: a tick that finds one waiting does nothing.
  const refresh = useCallback(() => {
    if (asking.current) return;
    const asked = {};
    asking.current = asked;
    call("getCloudEnrollmentState", {}, replyMs, reply => {
      if (asking.current !== asked) return;
      asking.current = null;
      if ("failed" in reply) {
        if (reply.code === methodNotFound) return setSupported(false);
        return setStateUnanswered(true);
      }
      const answered = reply.result as CloudEnrollmentState;
      setStateUnanswered(false);
      setState(answered);
      // The device has news of a request, which a failed start no longer describes.
      if (answered.status !== "idle") setProblem(null);
    });
  }, [call]);

  useEffect(() => {
    // A reply on a channel that was replaced never comes.
    asking.current = null;
    refresh();
  }, [refresh, refreshOn]);
  useInterval(refresh, pending ? statePollMs : null);
  useInterval(() => setNow(Date.now()), pending ? 1000 : null);

  // The page shows the adopted device only after it read the cloud state, which can fail.
  useEffect(() => {
    if (approved) onApproved();
  }, [approved, onApproved]);
  useInterval(onApproved, approved ? statePollMs : null);

  useEffect(() => onActive?.(active), [active, onActive]);

  useEffect(() => {
    if (focusAfter.current === "start" && pending) pendingBlock.current?.focus();
    else if (focusAfter.current === "cancel" && !pending) requestButton.current?.focus();
    else return;
    focusAfter.current = null;
  }, [pending]);

  const start = () => {
    if (active) return;
    setStarting(true);
    setProblem(null);
    const host = cloudHost(cloudAppUrl, cloudApiUrl);
    const failed = (failure: Problem) => {
      setStarting(false);
      setProblem(failure);
      // The device may hold a code all the same, when only its answer was lost.
      asking.current = null;
      refresh();
    };
    call("setCloudUrl", { apiUrl: cloudApiUrl, appUrl: cloudAppUrl }, replyMs, reply => {
      if ("failed" in reply) {
        setStarting(false);
        if (reply.failed.unanswered) return setProblem(reply.failed);
        return notifications.error(
          m.access_failed_update_cloud_url({ error: reply.failed.error || m.unknown_error() }),
        );
      }
      call("startCloudEnrollment", { sendScreen }, startReplyMs, reply => {
        if ("failed" in reply) return failed(reply.failed);
        const started = reply.result as { userCode: string; expiresAt: string };
        asking.current = null;
        setStarting(false);
        setStateUnanswered(false);
        setSentTo(host);
        setNow(Date.now());
        focusAfter.current = "start";
        setState({ status: "pending", ...started });
        // The state says whether an image went with the request.
        refresh();
      });
    });
  };

  const cancel = () => {
    if (cancelling) return;
    setCancelling(true);
    call("cancelCloudEnrollment", {}, replyMs, reply => {
      setCancelling(false);
      if ("failed" in reply) {
        return notifications.error(
          reply.failed.unanswered
            ? m.access_enroll_no_answer()
            : reply.failed.error || m.unknown_error(),
        );
      }
      asking.current = null;
      focusAfter.current = "cancel";
      setStateUnanswered(false);
      setState({ status: "idle" });
    });
  };

  if (!supported) return null;
  if (!state && !stateUnanswered) return null;

  const again = (text: string) => (
    <Button size="SM" theme="light" text={text} loading={starting} onClick={start} />
  );
  const failure: Problem | null = problem ?? (status === "failed" ? { error: state?.error } : null);
  const unanswered = (
    <div role="alert" className="flex flex-wrap items-center justify-center gap-x-3 gap-y-2">
      <FieldError error={m.access_enroll_no_answer()} />
      <Button size="XS" theme="light" text={m.retry()} onClick={refresh} />
    </div>
  );

  return (
    <SettingsSection>
      <SettingsItem
        title={m.access_enroll_title()}
        description={m.access_enroll_description()}
        action={
          <div className="flex flex-col items-end gap-2 max-md:items-stretch">
            {!pending && !approved && (
              <CheckboxWithLabel
                size="SM"
                label={m.access_enroll_send_screen()}
                checked={sendScreen}
                disabled={starting}
                onChange={event => setSendScreen(event.target.checked)}
              />
            )}
            <Button
              ref={requestButton}
              size="SM"
              theme="light"
              text={m.access_enroll_title()}
              disabled={!state || pending || approved || blocked}
              loading={starting}
              onClick={start}
            />
          </div>
        }
      />
      <div aria-live="polite" data-testid="cloud-enrollment-state">
        {!state && unanswered}
        {state?.status === "pending" && state.byPairing && (
          <div
            ref={pendingBlock}
            tabIndex={-1}
            data-testid="cloud-enrollment-by-pairing"
            className="grid justify-items-center gap-3 text-center outline-none"
          >
            <p className="text-sm leading-5 font-medium [overflow-wrap:anywhere] text-ink">
              <LoadingSpinner className="mr-1.5 inline size-3 align-[-1px] text-ink-subtle" />
              {m.access_pairing_being_added({ address: cloudHost(savedAppUrl, savedApiUrl) })}
            </p>
            {stateUnanswered && unanswered}
            <Button
              size="SM"
              theme="light"
              text={m.cancel()}
              loading={cancelling}
              onClick={cancel}
            />
          </div>
        )}
        {state?.status === "pending" && !state.byPairing && (
          <div
            ref={pendingBlock}
            tabIndex={-1}
            className="grid justify-items-center gap-3 text-center outline-none"
          >
            <p className="text-sm leading-5 font-medium text-ink">
              {m.access_enroll_pending_title()}
            </p>
            <p
              data-testid="cloud-enrollment-code"
              className="w-full rounded-xl bg-control px-2 py-4 font-mono text-[32px] leading-tight font-semibold tracking-[0.12em] text-ink ring-1 ring-line-strong select-all ring-inset sm:text-[44px]"
            >
              {state.userCode}
            </p>
            {state.screenSent && (
              <p className="text-[12.5px] leading-[18px] text-ink-subtle">
                {m.access_enroll_screen_sent()}
              </p>
            )}
            <p className="text-[12.5px] leading-[18px] text-ink-subtle">
              <LoadingSpinner className="mr-1.5 inline size-3 align-[-1px] text-ink-subtle" />
              {m.access_enroll_waiting({
                host: sentTo ?? cloudHost(savedAppUrl, savedApiUrl),
              })}{" "}
              <span role="timer" className="tabular-nums">
                {m.access_enroll_expires_in({
                  time: countdown(secondsLeft(state.expiresAt, now)),
                })}
              </span>
            </p>
            {stateUnanswered && unanswered}
            <Button
              size="SM"
              theme="light"
              text={m.cancel()}
              loading={cancelling}
              onClick={cancel}
            />
          </div>
        )}
        {approved && <SettingsItem status="ok" title={m.access_enroll_approved_title()} loading />}
        {!pending && !approved && failure?.unanswered && (
          <SettingsItem
            status="error"
            title={m.access_enroll_no_answer()}
            action={again(m.access_tls_tailscale_try_again())}
          />
        )}
        {!pending && !approved && failure && !failure.unanswered && (
          <SettingsItem
            status="error"
            title={
              cloudWasReached(failure.error)
                ? m.access_enroll_refused_title()
                : m.access_enroll_failed_title()
            }
            description={
              <>
                {!cloudWasReached(failure.error) && m.access_enroll_failed_description()}
                {failure.error && <span className="block break-words">{failure.error}</span>}
              </>
            }
            action={again(m.access_tls_tailscale_try_again())}
          />
        )}
        {!failure && status === "rejected" && (
          <SettingsItem
            status="error"
            title={m.access_enroll_rejected_title()}
            description={m.access_enroll_rejected_description()}
            action={again(m.access_enroll_title())}
          />
        )}
        {!failure && status === "expired" && (
          <SettingsItem
            status="attention"
            title={m.access_enroll_expired_title()}
            description={m.access_enroll_expired_description()}
            action={again(m.access_enroll_new_code())}
          />
        )}
      </div>
    </SettingsSection>
  );
}
