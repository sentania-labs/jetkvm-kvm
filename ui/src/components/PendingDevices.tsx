import { CloseButton, DialogTitle } from "@headlessui/react";
import { useCallback, useEffect, useRef, useState } from "react";
import { useInterval } from "usehooks-ts";

import api from "@/api";
import { formatters } from "@/utils";
import {
  attempt,
  clockTime,
  enrollments,
  failure,
  type FoundEnrollment,
  screenFrame,
  ScreenPlaceholder,
  useEnrollmentScreen,
} from "@components/AddDeviceByCode";
import { Button } from "@components/Button";
import { Checkbox } from "@components/Checkbox";
import { FieldError, InputFieldWithLabel } from "@components/InputField";
import Modal from "@components/Modal";
import { SettingsSection } from "@components/SettingsSection";
import { m } from "@localizations/messages.js";

const refreshMs = 4000;

interface PendingEnrollment extends FoundEnrollment {
  expiresAt: string;
}

// What the page keeps for one row. The cloud can give the code of an enrollment
// that is gone to another device, so the code alone does not name a row.
interface Row {
  name?: string;
  selected?: boolean;
  error?: string;
}
const rowKey = ({ userCode, deviceId, createdAt }: PendingEnrollment) =>
  `${userCode} ${deviceId} ${createdAt}`;

interface Outcome {
  approved: string[];
  failed: { key: string; userCode: string; reason: string }[];
  // Whether the codes that failed came from Approve selected.
  bulk: boolean;
}

function PendingDevice({
  enrollment,
  name,
  onName,
  selected,
  onSelect,
  error,
  busy,
  onApprove,
  onReject,
}: {
  enrollment: PendingEnrollment;
  name: string;
  onName: (name: string) => void;
  selected: boolean;
  onSelect: (selected: boolean) => void;
  error?: string;
  busy: boolean;
  onApprove: () => void;
  onReject: () => void;
}) {
  const { userCode, deviceId, createdAt, expiresAt, hasScreen } = enrollment;
  const screen = useEnrollmentScreen(enrollment);
  const [enlarged, setEnlarged] = useState(false);
  const screenAt = m.cloud_enroll_screen_at({ time: clockTime(createdAt) });

  return (
    <li
      data-testid={`pending-device-${userCode}`}
      data-row={rowKey(enrollment)}
      className="flex items-start gap-x-3 py-3.5 select-text first:pt-0 last:pb-0 lg:items-center"
    >
      <Checkbox
        size="SM"
        aria-label={m.cloud_pending_select({ code: userCode })}
        checked={selected}
        disabled={busy}
        onChange={event => onSelect(event.target.checked)}
      />
      <div className="grid min-w-0 flex-1 items-center gap-x-4 gap-y-3 lg:grid-cols-[160px_minmax(0,1.3fr)_minmax(0,1.2fr)_auto]">
        <div className="w-40">
          {screen.url ? (
            <button
              type="button"
              aria-label={m.cloud_pending_enlarge({ code: userCode })}
              className="block w-full cursor-zoom-in rounded-md outline-none hover:ring-2 hover:ring-accent focus-visible:ring-[3px] focus-visible:ring-accent/60"
              onClick={() => setEnlarged(true)}
            >
              <img src={screen.url} alt="" className={screenFrame} onError={screen.broken} />
            </button>
          ) : (
            <ScreenPlaceholder
              text={
                !hasScreen
                  ? m.cloud_pending_no_signal()
                  : screen.failed
                    ? m.cloud_enroll_screen_unavailable()
                    : ""
              }
            />
          )}
          {screen.url && (
            <p className="mt-1 text-[11px] leading-[14px] text-ink-subtle">{screenAt}</p>
          )}
        </div>
        <div className="min-w-0">
          <p className="font-mono text-lg leading-6 font-semibold tracking-[0.08em] text-ink">
            {userCode}
          </p>
          <p className="font-mono text-[12.5px] leading-5 break-all text-ink-muted">{deviceId}</p>
          <p className="text-xs leading-5 text-ink-subtle">
            {m.cloud_enroll_asked({ time: formatters.timeAgo(new Date(createdAt)) ?? "" })}
            {" · "}
            {m.cloud_pending_expires({ time: formatters.timeAgo(new Date(expiresAt)) ?? "" })}
          </p>
        </div>
        <InputFieldWithLabel
          size="SM"
          label={m.macro_name_label()}
          aria-label={m.cloud_pending_name_for({ code: userCode })}
          placeholder={m.register_device_name_placeholder()}
          data-1p-ignore
          value={name}
          disabled={busy}
          onChange={event => onName(event.target.value)}
        />
        <div className="flex flex-wrap gap-2">
          <Button
            size="XS"
            theme="primary"
            text={m.cloud_pending_approve()}
            aria-label={m.cloud_pending_approve_code({ code: userCode })}
            disabled={busy}
            onClick={onApprove}
          />
          <Button
            size="XS"
            theme="lightDanger"
            text={m.cloud_pending_reject()}
            aria-label={m.cloud_pending_reject_code({ code: userCode })}
            disabled={busy}
            onClick={onReject}
          />
        </div>
        {error && (
          <div role="alert" className="lg:col-span-full">
            <FieldError error={error} />
          </div>
        )}
      </div>
      <Modal open={enlarged && !!screen.url} onClose={() => setEnlarged(false)} placement="center">
        <div className="pointer-events-auto mx-auto w-full max-w-[720px] rounded-2xl bg-column p-3.5 text-left shadow-panel">
          <div className="mb-2.5 flex items-center justify-between gap-3">
            <DialogTitle className="text-[13px] leading-5 font-semibold text-ink">
              {m.cloud_pending_preview_title({ code: userCode })}
            </DialogTitle>
            <CloseButton as={Button} size="XS" theme="light" text={m.close()} />
          </div>
          {screen.url && (
            <img src={screen.url} alt={m.cloud_enroll_screen_alt()} className={screenFrame} />
          )}
          <p className="mt-2 text-xs leading-5 break-all text-ink-subtle">
            {screenAt} · {deviceId}
          </p>
        </div>
      </Modal>
    </li>
  );
}

export function PendingDevices({ onAdded }: { onAdded: () => void }) {
  // The cloud is asked whether it lists pending devices until it says yes or no.
  const [phase, setPhase] = useState<"asking" | "off" | "on">("asking");
  // Null until the first list arrives.
  const [pending, setPending] = useState<PendingEnrollment[] | null>(null);
  const [listError, setListError] = useState<string | null>(null);
  const [rows, setRows] = useState<Record<string, Row>>({});
  // The rows with an approval or a rejection on its way.
  const [acting, setActing] = useState<string[]>([]);
  const [approvingSelected, setApprovingSelected] = useState(false);
  const [outcome, setOutcome] = useState<Outcome | null>(null);
  const section = useRef<HTMLDivElement>(null);
  // The row that had the focus last. A busy row is disabled, which gives its focus up.
  const focusedRow = useRef<string | null>(null);
  const refocus = useRef(false);
  // The list or settings request whose answer is awaited, and the actions on their way.
  const asking = useRef<AbortController | null>(null);
  const actions = useRef(new Set<AbortController>());
  const mounted = useRef(false);

  useEffect(() => {
    mounted.current = true;
    const { current: outstanding } = actions;
    return () => {
      mounted.current = false;
      asking.current?.abort("left");
      asking.current = null;
      for (const request of outstanding) request.abort("left");
    };
  }, []);

  const setRow = (key: string, change: Row) =>
    setRows(current => ({ ...current, [key]: { ...current[key], ...change } }));

  // A row that leaves the list takes the focus with it. The section gets it instead.
  const keepFocus = (leaves: (key: string) => boolean) => {
    const key = focusedRow.current;
    if (!key || !leaves(key)) return;
    focusedRow.current = null;
    const active = document.activeElement;
    const inRow = active?.closest<HTMLElement>("[data-row]")?.dataset.row === key;
    if (inRow || active === document.body) refocus.current = true;
  };

  // Shows a list, and keeps what the page knows only for the rows that are in it.
  const show = useCallback((list: PendingEnrollment[] | null) => {
    const keys = new Set(list?.map(rowKey));
    keepFocus(key => !keys.has(key));
    setPending(list);
    setRows(current =>
      Object.fromEntries(Object.entries(current).filter(([key]) => keys.has(key))),
    );
  }, []);

  useEffect(() => {
    if (!refocus.current) return;
    refocus.current = false;
    section.current?.focus();
  }, [pending]);

  // One request at a time. An answer that was asked for before a row changed
  // here, or before the page was left, is dropped.
  const refresh = useCallback(async () => {
    if (asking.current || !mounted.current || phase === "off") return;
    const request = attempt();
    asking.current = request;
    const current = () => asking.current === request;
    let listing = phase === "on";
    try {
      if (!listing) {
        const res = await api.GET(`${enrollments}/settings`, { signal: request.signal });
        // A cloud without enrollments, or one that will not tell, lists nothing.
        if (!res.ok && res.status < 500 && res.status !== 429) {
          if (current()) setPhase("off");
          return;
        }
        const settings = res.ok ? ((await res.json()) as { pendingList?: boolean }) : null;
        if (!current() || !settings) return;
        if (!settings.pendingList) return setPhase("off");
        setPhase("on");
        listing = true;
      }
      const res = await api.GET(enrollments, { signal: request.signal });
      const list = res.ok ? ((await res.json()) as PendingEnrollment[]) : null;
      if (!current()) return;
      if (list) {
        setListError(null);
        show(list);
      } else if (res.status === 404) {
        // The cloud stopped listing. Nothing here can be acted on any more.
        setPhase("off");
        setListError(null);
        show(null);
      } else {
        setListError(failure(res));
      }
    } catch (e) {
      if (!current()) return;
      console.error(e);
      if (listing) setListError(failure(request.signal.aborted ? request.signal.reason : e));
    } finally {
      request.abort();
      if (current()) asking.current = null;
    }
  }, [phase, show]);

  useEffect(() => {
    void refresh();
  }, [refresh]);
  useInterval(refresh, phase === "off" ? null : refreshMs);

  // Answers with the reason for a failure, and with null when it worked. A row
  // that is done leaves the list at once, and a list that was asked for before
  // that is not shown.
  const act = async (enrollment: PendingEnrollment, action: "claim" | "reject") => {
    const key = rowKey(enrollment);
    const { userCode } = enrollment;
    const request = attempt();
    actions.current.add(request);
    setActing(current => [...current, key]);
    setRow(key, { error: undefined });
    let problem: unknown;
    try {
      const body =
        action === "claim"
          ? { userCode, name: rows[key]?.name?.trim() || undefined }
          : { userCode };
      const res = await api.POST(`${enrollments}/${action}`, body, { signal: request.signal });
      if (res.ok) {
        if (!mounted.current) return null;
        asking.current?.abort("left");
        asking.current = null;
        keepFocus(leaving => leaving === key);
        setPending(list => list?.filter(candidate => rowKey(candidate) !== key) ?? null);
        if (action === "claim") onAdded();
        return null;
      }
      problem = res;
    } catch (e) {
      problem = request.signal.aborted ? request.signal.reason : e;
      if (problem !== "left") console.error(e);
    } finally {
      request.abort();
      actions.current.delete(request);
      if (mounted.current) setActing(current => current.filter(candidate => candidate !== key));
    }
    const reason = failure(problem);
    if (mounted.current) setRow(key, { error: reason });
    return reason;
  };

  // The reason stays below the list, where a row that expires cannot take it away.
  const one = async (enrollment: PendingEnrollment, action: "claim" | "reject") => {
    setOutcome(null);
    const reason = await act(enrollment, action);
    if (reason && mounted.current) {
      const failed = [{ key: rowKey(enrollment), userCode: enrollment.userCode, reason }];
      setOutcome({ approved: [], failed, bulk: false });
    }
  };

  const chosen = pending?.filter(enrollment => rows[rowKey(enrollment)]?.selected) ?? [];

  // One at a time, so the cloud's limit on claims is not hit by a burst. Each
  // claim has its own deadline, so the rows that follow always get their turn.
  const approveSelected = async () => {
    if (approvingSelected) return;
    setApprovingSelected(true);
    setOutcome(null);
    const result: Outcome = { approved: [], failed: [], bulk: true };
    for (const enrollment of chosen) {
      if (!mounted.current) return;
      const reason = await act(enrollment, "claim");
      if (reason)
        result.failed.push({ key: rowKey(enrollment), userCode: enrollment.userCode, reason });
      else result.approved.push(enrollment.userCode);
    }
    if (!mounted.current) return;
    setOutcome(result);
    setApprovingSelected(false);
  };

  if (phase !== "on" || (!pending && !listError)) return null;

  return (
    <div
      ref={section}
      tabIndex={-1}
      className="space-y-6 outline-none"
      onFocus={event => {
        const row = event.target.closest<HTMLElement>("[data-row]");
        focusedRow.current = row?.dataset.row ?? null;
      }}
    >
      <SettingsSection
        title={m.cloud_pending_title()}
        description={m.cloud_pending_description()}
        action={{
          text: m.cloud_pending_approve_selected(),
          disabled: approvingSelected || chosen.length === 0,
          onClick: approveSelected,
        }}
      >
        {listError && (
          <div role="alert" className="flex flex-wrap items-center gap-x-3 gap-y-2">
            <FieldError error={`${m.cloud_pending_list_failed()} ${listError}`} />
            <Button size="XS" theme="light" text={m.retry()} onClick={refresh} />
          </div>
        )}
        {pending?.length === 0 && (
          <div className="text-center text-[13px] leading-5 text-ink-subtle">
            <p className="font-medium text-ink">{m.cloud_pending_empty_title()}</p>
            <p>{m.cloud_pending_empty_description()}</p>
          </div>
        )}
        {!!pending?.length && (
          <ul className="divide-y divide-line">
            {pending.map(enrollment => {
              const key = rowKey(enrollment);
              const row = rows[key] ?? {};
              return (
                <PendingDevice
                  key={key}
                  enrollment={enrollment}
                  name={row.name ?? ""}
                  onName={name => setRow(key, { name })}
                  selected={!!row.selected}
                  onSelect={selected => setRow(key, { selected })}
                  error={row.error}
                  busy={acting.includes(key) || (approvingSelected && !!row.selected)}
                  onApprove={() => one(enrollment, "claim")}
                  onReject={() => one(enrollment, "reject")}
                />
              );
            })}
          </ul>
        )}
      </SettingsSection>
      <div role="status" className="space-y-1 text-[13px] leading-5 empty:hidden">
        {outcome && outcome.approved.length > 0 && (
          <p className="text-green-700 dark:text-green-300">
            {m.cloud_pending_approved({ codes: outcome.approved.join(", ") })}
          </p>
        )}
        {outcome?.bulk && outcome.failed.length > 0 && (
          <p className="text-danger-ink">
            {m.cloud_pending_failed({
              codes: outcome.failed.map(({ userCode }) => userCode).join(", "),
            })}
          </p>
        )}
        {/* A row that is still listed shows its own reason. */}
        {outcome?.failed
          .filter(({ key }) => !pending?.some(enrollment => rowKey(enrollment) === key))
          .map(({ key, userCode, reason }) => (
            <p key={key} className="text-danger-ink">
              <span className="font-mono">{userCode}</span> {reason}
            </p>
          ))}
      </div>
      <h2 className="mb-2 px-1 text-[15px] leading-6 font-semibold text-ink md:text-sm md:leading-5">
        {m.cloud_pending_your_devices()}
      </h2>
    </div>
  );
}
