import { CheckIcon } from "@phosphor-icons/react/Check";
import { type FormEvent, useCallback, useEffect, useId, useRef, useState } from "react";
import { useInterval } from "usehooks-ts";

import api from "@/api";
import { cx } from "@/cva.config";
import { CLOUD_API } from "@/ui.config";
import { maxAddresses, parseAddresses } from "@/utils/addressList";
import { countdown, normalizeUserCode, secondsLeft } from "@/utils/cloudEnrollment";
import {
  canAct,
  hasSharedPassword,
  maxPasswordBytes,
  minPasswordBytes,
  newPasswordProblem,
  type ProbeAnswer,
  type Problem,
  problemOf,
  queue,
  type Row,
  type RowEvent,
  rowsFromProbe,
  step,
  tally,
  usableSecrets,
} from "@/utils/pairing";
import { Button } from "@components/Button";
import { Checkbox } from "@components/Checkbox";
import { FieldError, InputFieldWithLabel } from "@components/InputField";
import InputField from "@components/InputField";
import LoadingSpinner from "@components/LoadingSpinner";
import TextArea from "@components/TextArea";
import { m } from "@localizations/messages.js";

const enrollments = `${CLOUD_API}/devices/enrollments`;
const pairings = `${CLOUD_API}/devices/pairings`;

// A search goes to the cloud in parts, one after the other, so the table fills as
// they return.
const probePart = 32;
// How long the cloud gets. It calls a part a few at a time and waits for the silent
// ones. An add waits up to 20 s for the KVM, and may first wait its turn.
const probeMs = 120_000;
const startMs = 30_000;
const completeMs = 45_000;
// The cloud takes this many pairing calls of one person at a time, and one search.
// What is over is refused as busy, also while a call that was given up still ends.
const atOnce = 4;
const busyWaitMs = 1000;
const busyTries = 30;

type Answer = { ok: true; body: unknown } | { ok: false; status: number; error: unknown };

// One request with a deadline. It never rejects, and never logs what was sent:
// that can hold a password.
async function post(
  url: string,
  body: object,
  timeoutMs: number,
  requests: Set<AbortController>,
): Promise<Answer> {
  const request = new AbortController();
  requests.add(request);
  const timer = setTimeout(() => request.abort("timeout"), timeoutMs);
  try {
    const res = await api.POST(url, body, { signal: request.signal });
    const json: unknown = await res.json().catch(() => null);
    // An answer that was cut off by the deadline has no body to go by.
    if (request.signal.aborted) return { ok: false, status: 0, error: "timeout" };
    if (res.ok && json) return { ok: true, body: json };
    return { ok: false, status: res.status, error: (json as { error?: unknown } | null)?.error };
  } catch {
    return { ok: false, status: 0, error: request.signal.aborted ? "timeout" : undefined };
  } finally {
    clearTimeout(timer);
    requests.delete(request);
  }
}

// Asks again for as long as the cloud says it is busy with earlier calls. `wanted`
// says whether the answer still has a reader.
async function postWhenFree(
  url: string,
  body: object,
  timeoutMs: number,
  requests: Set<AbortController>,
  wanted: () => boolean,
): Promise<Answer> {
  for (let tries = 1; ; tries++) {
    const answer = await post(url, body, timeoutMs, requests);
    if (answer.ok || answer.error !== "busy" || tries >= busyTries || !wanted()) return answer;
    await new Promise(resolve => setTimeout(resolve, busyWaitMs));
    if (!wanted()) return answer;
  }
}

// Whether this cloud takes addresses. Asked until it says.
export function useByAddress() {
  const [byAddress, setByAddress] = useState<boolean | null>(null);
  const asking = useRef(false);

  const ask = useCallback(async () => {
    if (asking.current) return;
    asking.current = true;
    try {
      const res = await api.GET(`${enrollments}/settings`, {
        signal: AbortSignal.timeout(15_000),
      });
      if (res.ok) {
        const settings = (await res.json()) as { byAddress?: boolean };
        setByAddress(settings.byAddress === true);
      } else if (res.status < 500 && res.status !== 429) {
        setByAddress(false);
      }
    } catch (e) {
      console.error(e);
    } finally {
      asking.current = false;
    }
  }, []);

  useEffect(() => {
    void ask();
  }, [ask]);
  useInterval(ask, byAddress === null ? 4000 : null);

  return byAddress === true;
}

const countText = (count: number) =>
  count === 1 ? m.cloud_address_count_one() : m.cloud_address_count_other({ count });

const kindText = (kind: Row["kind"]) =>
  ({
    code: m.cloud_address_kind_code,
    password: m.cloud_address_kind_password,
    new: m.cloud_address_kind_new,
    adopted: m.cloud_address_kind_adopted,
    pending: m.cloud_address_kind_pending,
    unsupported: m.cloud_address_kind_unsupported,
    not_allowed: m.cloud_address_kind_not_allowed,
    other: m.cloud_address_kind_other,
  })[kind]();

const blockedText = (kind: Row["kind"]) => {
  switch (kind) {
    case "adopted":
      return m.cloud_address_why_adopted();
    case "pending":
      return m.cloud_address_why_pending();
    case "unsupported":
      return m.cloud_address_why_unsupported();
    case "not_allowed":
      return m.cloud_address_why_not_allowed();
    case "other":
      return m.cloud_address_why_other();
    default:
      return null;
  }
};

function problemText(row: Row, problem: Problem) {
  if (problem === "wrong_code") {
    const count = row.pairing?.attemptsLeft ?? 0;
    return count === 1
      ? m.cloud_address_wrong_code_one()
      : m.cloud_address_wrong_code_other({ count });
  }
  return {
    wrong_password: m.cloud_address_wrong_password,
    codes_used_up: m.cloud_address_codes_used,
    code_expired: m.cloud_address_code_expired,
    adopted: m.cloud_address_why_adopted,
    pending: m.cloud_address_why_pending,
    unsupported: m.cloud_address_why_unsupported,
    not_allowed: m.cloud_address_why_not_allowed,
    invalid: m.cloud_address_refused,
    rate_limited: m.cloud_address_rate_limited,
    busy: m.cloud_address_busy,
    unreachable: m.cloud_address_unreachable,
    cloud_unreachable: m.cloud_address_cloud_unreachable,
    cloud_tls: m.cloud_address_cloud_tls,
    claim_failed: m.cloud_address_claim_failed,
    timeout: m.cloud_address_timeout,
    failed: m.cloud_address_failed,
  }[problem]();
}

function findFailure(answer: Extract<Answer, { ok: false }>) {
  if (answer.error === "timeout") return m.cloud_enroll_no_answer();
  if (answer.error === "busy") return m.cloud_address_search_busy();
  if (answer.status === 429) return m.cloud_enroll_rate_limited();
  return m.cloud_enroll_failed({ error: String(answer.status || m.unknown_error()) });
}

// A password a browser must not offer to keep under the cloud's name.
const secret = {
  type: "password",
  autoComplete: "one-time-code",
  "data-1p-ignore": true,
  "data-lpignore": "true",
} as const;

interface Typed {
  name?: string;
  code?: string;
  password?: string;
}

function RowItem({
  row,
  typed,
  onType,
  shared,
  sharedPassword,
  include,
  now,
  onShowCode,
  onAdd,
}: {
  row: Row;
  typed: Typed;
  onType: (change: Typed) => void;
  // Whether the password of the field for all rows goes to this one.
  shared: boolean;
  sharedPassword: string;
  // Whether this row is among those of that field. Absent without the field.
  include?: { checked: boolean; onChange: (checked: boolean) => void };
  now: number;
  onShowCode: () => void;
  onAdd: () => void;
}) {
  const action = useRef<HTMLDivElement>(null);
  const codeInput = useRef<HTMLInputElement>(null);
  const hadFocus = useRef(false);
  const errorId = useId();
  const { address, kind, phase, problem, pairing } = row;

  // What the row offers changes with its phase. Focus that was in it stays in it.
  useEffect(() => {
    if (!hadFocus.current) return;
    const box = action.current;
    if (!box || (document.activeElement !== document.body && !box.contains(document.activeElement)))
      return;
    box
      .querySelector<HTMLElement>("input:not(:disabled), button:not(:disabled), [tabindex]")
      ?.focus();
  }, [phase, kind]);

  // A wrong code is typed again from the start.
  useEffect(() => {
    if (problem === "wrong_code") codeInput.current?.select();
  }, [problem, pairing?.attemptsLeft]);

  const blocked = blockedText(kind);
  const wait = row.startAfter ? Math.max(Math.ceil((row.startAfter - now) / 1000), 0) : 0;
  const error = problem && !blocked && (
    <div role="alert" id={errorId}>
      <FieldError error={problemText(row, problem)} />
    </div>
  );
  const invalid = problem ? true : undefined;
  const describedBy = problem ? errorId : undefined;
  const progress = (text: string) => (
    <span tabIndex={-1} className="flex items-center gap-1.5 text-[13px] text-ink-subtle">
      <LoadingSpinner className="size-3.5 text-ink-subtle" />
      {text}
    </span>
  );

  let content;
  if (blocked) {
    content = <span className="text-[13px] leading-5 text-ink-subtle">{blocked}</span>;
  } else if (phase === "added") {
    content = (
      <span
        tabIndex={-1}
        className="flex items-center gap-1 text-[13px] font-medium text-green-700 dark:text-green-300"
      >
        <CheckIcon className="size-4" />
        {m.cloud_address_added()}
      </span>
    );
  } else if (phase === "asking") {
    content = progress(m.cloud_address_asking());
  } else if (phase === "queued") {
    content = progress(m.cloud_address_waiting());
  } else if (phase === "adding") {
    content = progress(m.cloud_address_adding());
  } else if (kind === "password") {
    content = (
      <>
        <form
          className="flex flex-wrap items-center gap-2"
          onSubmit={event => {
            event.preventDefault();
            onAdd();
          }}
        >
          <div className="w-48 max-w-full">
            <InputField
              {...secret}
              size="SM"
              aria-label={
                shared
                  ? m.cloud_address_password_different({ address })
                  : m.cloud_address_password_of({ address })
              }
              placeholder={
                shared ? m.cloud_address_same_as_above() : m.cloud_address_local_password()
              }
              value={typed.password ?? ""}
              aria-invalid={invalid}
              aria-describedby={describedBy}
              onChange={event => onType({ password: event.target.value })}
            />
          </div>
          <Button
            size="XS"
            theme="light"
            type="submit"
            text={m.cloud_address_row_add()}
            aria-label={m.cloud_address_row_add_of({ address })}
            loading={false}
            disabled={!(typed.password || (shared && sharedPassword))}
          />
        </form>
        {include && (
          <label className="flex items-center gap-1.5 text-xs text-ink-subtle">
            <Checkbox
              size="SM"
              aria-label={m.cloud_address_include({ address })}
              checked={include.checked}
              onChange={event => include.onChange(event.target.checked)}
            />
            {!include.checked
              ? m.cloud_address_left_out()
              : typed.password
                ? m.cloud_address_own_password()
                : m.cloud_address_shared_password()}
          </label>
        )}
        {error}
      </>
    );
  } else if (phase === "code") {
    content = (
      <>
        <form
          className="flex flex-wrap items-center gap-2"
          onSubmit={event => {
            event.preventDefault();
            if (!normalizeUserCode(typed.code ?? "")) return codeInput.current?.focus();
            onAdd();
          }}
        >
          <div className="w-36">
            <InputField
              ref={codeInput}
              size="SM"
              className="font-mono tracking-wider uppercase"
              placeholder="XXXX-XXXX"
              maxLength={11}
              autoComplete="off"
              autoCapitalize="characters"
              spellCheck={false}
              data-1p-ignore
              aria-label={m.cloud_address_code_for({ address })}
              aria-invalid={invalid}
              aria-describedby={describedBy}
              value={typed.code ?? ""}
              onChange={event => onType({ code: event.target.value })}
            />
          </div>
          <span role="timer" className="text-xs text-ink-subtle tabular-nums">
            {countdown(secondsLeft(pairing?.expiresAt, now))}
          </span>
          <Button
            size="XS"
            theme="primary"
            type="submit"
            text={m.cloud_address_row_add()}
            aria-label={m.cloud_address_row_add_of({ address })}
            loading={false}
          />
        </form>
        {error}
      </>
    );
  } else {
    content = (
      <div className="flex flex-wrap items-center gap-x-2">
        <Button
          size="XS"
          theme="light"
          text={
            wait > 0
              ? m.cloud_address_show_code_wait({ seconds: wait })
              : m.cloud_address_show_code()
          }
          aria-label={wait > 0 ? undefined : m.cloud_address_show_code_of({ address })}
          disabled={wait > 0}
          onClick={onShowCode}
        />
        {error}
      </div>
    );
  }

  return (
    <li
      data-address={address}
      className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3.5 gap-y-1.5 px-3.5 py-2.5 md:grid-cols-[118px_170px_minmax(120px,1fr)_minmax(0,2fr)]"
    >
      <span className="font-mono text-[13px] [overflow-wrap:anywhere] text-ink">{address}</span>
      <span className="text-[13px] text-ink-muted max-md:text-right">{kindText(kind)}</span>
      <div className={cx("max-md:col-span-full", blocked && "max-md:hidden")}>
        {!blocked && (
          <InputField
            size="SM"
            aria-label={m.cloud_address_name_for({ address })}
            placeholder={m.cloud_enroll_name_label()}
            data-1p-ignore
            autoComplete="off"
            value={(phase === "added" ? row.addedName : typed.name) ?? ""}
            disabled={phase === "added" || phase === "queued" || phase === "adding"}
            onChange={event => onType({ name: event.target.value })}
          />
        )}
      </div>
      <div
        ref={action}
        className="grid min-w-0 gap-1 max-md:col-span-full"
        onFocus={() => (hadFocus.current = true)}
        onBlur={event => {
          if (event.relatedTarget && !event.currentTarget.contains(event.relatedTarget))
            hadFocus.current = false;
        }}
      >
        {content}
      </div>
    </li>
  );
}

// Everything typed here, passwords included, lives in this component's state and
// goes with it when the panel closes.
function Panel({ onClose, onAdded }: { onClose: () => void; onAdded: () => void }) {
  const [text, setText] = useState("");
  const [findError, setFindError] = useState<string | null>(null);
  const [looking, setLooking] = useState(false);
  const [rows, setRows] = useState<Row[] | null>(null);
  const [silent, setSilent] = useState<string[]>([]);
  const [typed, setTyped] = useState<Record<string, Typed>>({});
  const [shared, setShared] = useState("");
  // The rows that are left out of the field for all rows.
  const [leftOut, setLeftOut] = useState<string[]>([]);
  const [password, setPassword] = useState("");
  const [repeat, setRepeat] = useState("");
  const [passwordProblem, setPasswordProblem] =
    useState<ReturnType<typeof newPasswordProblem>>(null);
  const [now, setNow] = useState(() => Date.now());

  // The rows as they are now, for answers that come after a render.
  const current = useRef<Row[] | null>(null);
  // Counts the searches. An answer for an earlier one is for nobody.
  const search = useRef(0);
  const requests = useRef(new Set<AbortController>());
  const jobs = useRef<ReturnType<typeof queue>>(null);
  jobs.current ??= queue(atOnce);
  const addressInput = useRef<HTMLTextAreaElement>(null);
  const passwordInput = useRef<HTMLInputElement>(null);
  const repeatInput = useRef<HTMLInputElement>(null);
  const headingId = useId();
  const addressId = useId();
  const countId = useId();
  const errorId = useId();
  const sharedId = useId();

  // Shows the rows, and drops every secret that none of them can use any more.
  const show = (next: Row[] | null) => {
    current.current = next;
    setRows(next);
    const list = next ?? [];
    setTyped(all =>
      Object.fromEntries(
        list.map(row => {
          const entry = { ...all[row.address] };
          const usable = usableSecrets(row);
          if (!usable.password) delete entry.password;
          if (!usable.code) delete entry.code;
          return [row.address, entry];
        }),
      ),
    );
    if (!hasSharedPassword(list) || !list.some(row => usableSecrets(row).password)) setShared("");
    if (!list.some(row => row.kind === "new" && row.phase !== "added")) {
      setPassword("");
      setRepeat("");
      setPasswordProblem(null);
    }
  };
  const apply = (address: string, event: RowEvent) => {
    const list = current.current;
    if (!list) return undefined;
    const next = list.map(row => (row.address === address ? step(row, event) : row));
    show(next);
    return next.find(row => row.address === address);
  };
  const type = (address: string, change: Typed) =>
    setTyped(all => ({ ...all, [address]: { ...all[address], ...change } }));

  // Drops what is under way, and every password that waits its turn.
  const stop = useCallback(() => {
    search.current++;
    jobs.current?.clear();
    for (const request of requests.current) request.abort("left");
  }, []);
  useEffect(() => stop, [stop]);

  useEffect(() => addressInput.current?.focus(), []);

  const ticking = rows?.some(row => row.phase === "code" || row.startAfter);
  useInterval(
    () => {
      const time = Date.now();
      setNow(time);
      const list = current.current;
      if (!list) return;
      const next = list.map(row => step(row, { type: "tick", now: time }));
      if (next.some((row, index) => row !== list[index])) show(next);
    },
    ticking ? 500 : null,
  );

  const parsed = parseAddresses(text);
  const over = !parsed.invalid && (parsed.count ?? 0) > maxAddresses;
  const tooMany = over
    ? m.cloud_address_too_many({ count: parsed.count!, max: maxAddresses })
    : null;

  const find = async (event?: FormEvent) => {
    event?.preventDefault();
    // Enter does what the button does, which waits for the running search.
    if (looking) return;
    if (over) return addressInput.current?.focus();
    if (parsed.invalid !== undefined || !parsed.count) {
      setFindError(
        parsed.invalid === undefined
          ? m.cloud_address_empty()
          : parsed.ipv6Range
            ? m.cloud_address_ipv6_range({ text: parsed.invalid })
            : m.cloud_address_invalid({ text: parsed.invalid }),
      );
      return addressInput.current?.focus();
    }
    stop();
    const asked = search.current;
    const addresses = parsed.addresses!;
    show(null);
    setSilent([]);
    setLeftOut([]);
    setFindError(null);
    setLooking(true);
    const wanted = () => search.current === asked;
    for (let from = 0; from < addresses.length; from += probePart) {
      const part = addresses.slice(from, from + probePart);
      const answer = await postWhenFree(
        `${pairings}/probe`,
        { addresses: part },
        probeMs,
        requests.current,
        wanted,
      );
      if (!wanted()) return;
      // What earlier parts found stays on the screen.
      if (!answer.ok || !Array.isArray(answer.body)) {
        setFindError(
          answer.ok ? m.cloud_enroll_failed({ error: m.unknown_error() }) : findFailure(answer),
        );
        break;
      }
      const found = rowsFromProbe(part, answer.body as ProbeAnswer[]);
      setSilent(earlier => [...earlier, ...found.silent]);
      show([...(current.current ?? []), ...found.rows]);
    }
    setLooking(false);
  };

  const showCode = async (address: string) => {
    const asked = search.current;
    const row = current.current?.find(candidate => candidate.address === address);
    if (!row || !canAct(row)) return;
    apply(address, { type: "ask" });
    const answer = await post(pairings, { address }, startMs, requests.current);
    if (search.current !== asked) return;
    const time = Date.now();
    setNow(time);
    if (!answer.ok) {
      const problem = problemOf(answer.status, answer.error);
      return void apply(address, { type: "startFailed", problem, now: time });
    }
    const started = answer.body as { mode?: string; pairingId?: string; expiresAt?: string };
    if (started.mode === "password") {
      // One more KVM would get what was typed for all, so it is typed again.
      setShared("");
      return void apply(address, { type: "passwordMode" });
    }
    if (!started.pairingId || !started.expiresAt)
      return void apply(address, { type: "startFailed", problem: "failed", now: time });
    type(address, { code: "" });
    apply(address, {
      type: "code",
      pairingId: started.pairingId,
      expiresAt: started.expiresAt,
      now: time,
    });
  };

  // Sends the proof for one row when its turn comes.
  const complete = (address: string, proof: object, by: "code" | "password") => {
    const asked = search.current;
    const name = typed[address]?.name?.trim() || undefined;
    if (apply(address, { type: "queue" })?.phase !== "queued") return;
    jobs.current!.add(async () => {
      if (search.current !== asked) return;
      apply(address, { type: "send" });
      const answer = await postWhenFree(
        `${pairings}/complete`,
        { address, ...proof, name },
        completeMs,
        requests.current,
        () => search.current === asked,
      );
      if (search.current !== asked) return;
      if (!answer.ok) {
        const problem = problemOf(answer.status, answer.error, by);
        return void apply(address, { type: "failed", problem, now: Date.now() });
      }
      const device = answer.body as { deviceId: string; name?: string | null };
      apply(address, { type: "added", name: device.name || device.deviceId });
      onAdded();
    });
  };

  const add = (row: Row) => {
    const entry = typed[row.address] ?? {};
    if (row.kind === "password") {
      const proof = entry.password || (several && !leftOut.includes(row.address) && shared);
      if (proof) complete(row.address, { password: proof }, "password");
      return;
    }
    const code = normalizeUserCode(entry.code ?? "");
    if (!row.pairing || !code) return;
    if (row.kind === "new") {
      const problem = newPasswordProblem(password, repeat);
      setPasswordProblem(problem);
      if (problem) return (problem === "mismatch" ? repeatInput : passwordInput).current?.focus();
    }
    complete(
      row.address,
      {
        pairingId: row.pairing.id,
        code,
        setLocalPassword: row.kind === "new" && password ? password : undefined,
      },
      "code",
    );
  };

  // One password for several is offered only once the search has finished, so that
  // no KVM joins those it goes to after it was typed.
  const several = !looking && !!rows && hasSharedPassword(rows);
  const open = rows?.filter(row => row.kind === "password" && canAct(row)) ?? [];
  const chosen = open.filter(row => !leftOut.includes(row.address));
  const own = chosen.filter(row => typed[row.address]?.password).length;
  const sharing = chosen.length - own;
  const summary = tally(rows ?? []);
  const passwordError =
    passwordProblem === "short"
      ? m.cloud_address_password_short({ min: minPasswordBytes })
      : passwordProblem === "long"
        ? m.cloud_address_password_long({ max: maxPasswordBytes })
        : passwordProblem === "mismatch"
          ? m.cloud_address_password_mismatch()
          : null;
  // A problem that was shown goes as soon as what is typed has none.
  const typeNewPassword = (next: string, nextRepeat: string) => {
    setPassword(next);
    setRepeat(nextRepeat);
    if (!newPasswordProblem(next, nextRepeat)) setPasswordProblem(null);
  };

  return (
    <section
      aria-labelledby={headingId}
      className="grid gap-3 rounded-xl bg-surface p-4 select-text"
    >
      <h2 id={headingId} className="text-sm leading-5 font-semibold text-ink">
        {m.cloud_address_add()}
      </h2>
      <form onSubmit={find} noValidate className="space-y-1">
        <label htmlFor={addressId} className="text-[13px] font-medium text-ink">
          {m.cloud_address_label()}
        </label>
        <div className="flex max-w-2xl items-start gap-2 max-sm:flex-col">
          <TextArea
            ref={addressInput}
            id={addressId}
            rows={1}
            className="min-h-9 py-1.5! font-mono text-[13px] max-sm:text-base"
            placeholder="192.0.2.10, 192.0.2.10-40, 192.0.2.0/24"
            autoComplete="off"
            spellCheck={false}
            value={text}
            aria-invalid={over || findError ? true : undefined}
            aria-describedby={`${countId} ${errorId}`}
            onChange={event => {
              setText(event.target.value);
              setFindError(null);
            }}
            onKeyDown={event => {
              if (event.key !== "Enter" || event.shiftKey || event.nativeEvent.isComposing) return;
              event.preventDefault();
              void find();
            }}
          />
          <Button
            size="SM"
            theme="primary"
            type="submit"
            text={m.cloud_address_find()}
            loading={looking}
          />
        </div>
      </form>
      <p id={countId} aria-live="polite" className="text-[12.5px] text-ink-subtle empty:hidden">
        {!parsed.invalid && !over && parsed.count
          ? looking
            ? m.cloud_address_looking({ addresses: countText(parsed.count) })
            : countText(parsed.count)
          : null}
      </p>
      <div role="alert" id={errorId} className="empty:hidden">
        {(tooMany ?? findError) && <FieldError error={tooMany ?? findError} />}
      </div>

      {rows && (
        <>
          {(several || rows.some(row => row.kind === "new")) && (
            <div className="flex flex-wrap items-start gap-x-6 gap-y-3">
              {several && (
                <form
                  className="space-y-1"
                  onSubmit={event => {
                    event.preventDefault();
                    if (shared && sharing) for (const row of chosen) add(row);
                  }}
                >
                  <label htmlFor={sharedId} className="block text-[13px] font-medium text-ink">
                    {sharing === 1
                      ? m.cloud_address_shared_label_one()
                      : m.cloud_address_shared_label_other({ count: sharing })}
                  </label>
                  <div className="flex flex-wrap items-center gap-2">
                    <div className="w-56 max-w-full">
                      <InputField
                        {...secret}
                        id={sharedId}
                        size="SM"
                        value={shared}
                        onChange={event => setShared(event.target.value)}
                      />
                    </div>
                    <Button
                      size="SM"
                      theme="primary"
                      type="submit"
                      text={
                        sharing === 1
                          ? m.cloud_address_add_with_one()
                          : m.cloud_address_add_with_other({ count: sharing })
                      }
                      loading={false}
                      disabled={!shared || !sharing}
                    />
                  </div>
                  {own > 0 && (
                    <p className="text-[12.5px] leading-[18px] text-ink-subtle">
                      {own === 1
                        ? m.cloud_address_also_own_one()
                        : m.cloud_address_also_own_other({ count: own })}
                    </p>
                  )}
                </form>
              )}
              {rows.some(row => row.kind === "new") && (
                <fieldset className="min-w-0 space-y-1.5">
                  <legend className="mb-1 text-[13px] font-semibold text-ink">
                    {m.cloud_address_new_title()}
                  </legend>
                  <div className="flex flex-wrap gap-2">
                    <div className="w-56 max-w-full">
                      <InputFieldWithLabel
                        {...secret}
                        ref={passwordInput}
                        size="SM"
                        label={m.cloud_address_password()}
                        value={password}
                        aria-invalid={
                          passwordProblem && passwordProblem !== "mismatch" ? true : undefined
                        }
                        onChange={event => typeNewPassword(event.target.value, repeat)}
                      />
                    </div>
                    <div className="w-56 max-w-full">
                      <InputFieldWithLabel
                        {...secret}
                        ref={repeatInput}
                        size="SM"
                        label={m.cloud_address_repeat()}
                        value={repeat}
                        aria-invalid={passwordProblem === "mismatch" ? true : undefined}
                        onChange={event => typeNewPassword(password, event.target.value)}
                        onBlur={() => setPasswordProblem(newPasswordProblem(password, repeat))}
                      />
                    </div>
                  </div>
                  <p
                    role="status"
                    className={cx(
                      "text-[12.5px] leading-[18px]",
                      passwordError ? "text-danger-ink" : "text-ink-subtle",
                    )}
                  >
                    {passwordError ?? m.cloud_address_new_note()}
                  </p>
                </fieldset>
              )}
            </div>
          )}

          <div className="rounded-[10px] bg-column ring-1 ring-line ring-inset">
            {rows.length > 0 && (
              <>
                <div
                  aria-hidden="true"
                  className="grid grid-cols-[118px_170px_minmax(120px,1fr)_minmax(0,2fr)] gap-x-3.5 border-b border-line px-3.5 py-2 text-[11px] tracking-wider text-ink-subtle uppercase max-md:hidden"
                >
                  <span>{m.cloud_address_column_address()}</span>
                  <span>{m.cloud_address_column_kind()}</span>
                  <span>{m.cloud_address_column_name()}</span>
                </div>
                <ul className="divide-y divide-line">
                  {rows.map(row => (
                    <RowItem
                      key={row.address}
                      row={row}
                      typed={typed[row.address] ?? {}}
                      onType={change => type(row.address, change)}
                      shared={several && !leftOut.includes(row.address)}
                      sharedPassword={shared}
                      include={
                        several && row.kind === "password" && canAct(row)
                          ? {
                              checked: !leftOut.includes(row.address),
                              onChange: checked =>
                                setLeftOut(all =>
                                  checked
                                    ? all.filter(address => address !== row.address)
                                    : [...all, row.address],
                                ),
                            }
                          : undefined
                      }
                      now={now}
                      onShowCode={() => void showCode(row.address)}
                      onAdd={() => add(row)}
                    />
                  ))}
                </ul>
              </>
            )}
            {silent.length > 0 && (
              <details
                className={cx(
                  "px-3.5 py-2 text-[13px] text-ink-subtle",
                  rows.length > 0 && "border-t border-line",
                )}
              >
                <summary className="cursor-pointer">
                  {silent.length === 1
                    ? m.cloud_address_silent_one()
                    : m.cloud_address_silent_other({ count: silent.length })}
                </summary>
                <p className="mt-1 font-mono text-xs [overflow-wrap:anywhere]">
                  {silent.join(", ")}
                </p>
              </details>
            )}
          </div>
        </>
      )}

      <div role="status" className="empty:hidden">
        {summary.tried && (
          <div className="rounded-lg bg-green-600/10 px-3 py-2.5 text-[13px] dark:bg-green-400/15">
            <p className="font-semibold text-green-700 dark:text-green-300">
              {[
                m.cloud_address_summary_added({ count: summary.added }),
                summary.attention.length === 1 && m.cloud_address_summary_attention_one(),
                summary.attention.length > 1 &&
                  m.cloud_address_summary_attention_other({ count: summary.attention.length }),
                summary.todo > 0 && m.cloud_address_summary_todo({ count: summary.todo }),
              ]
                .filter(Boolean)
                .join(", ")}
            </p>
            {summary.attention.length > 0 && (
              <ul className="mt-1 list-disc pl-4 text-ink">
                {summary.attention.map(row => (
                  <li key={row.address}>
                    <span className="font-mono">{row.address}</span>{" "}
                    {blockedText(row.kind) ?? problemText(row, row.problem!)}
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </div>

      <div>
        <Button size="SM" theme="light" text={m.close()} onClick={onClose} />
      </div>
    </section>
  );
}

export function AddByAddress({
  open,
  onClose,
  onAdded,
}: {
  open: boolean;
  onClose: () => void;
  onAdded: () => void;
}) {
  return open ? <Panel onClose={onClose} onAdded={onAdded} /> : null;
}
