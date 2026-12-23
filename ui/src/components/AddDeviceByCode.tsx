import { type FormEvent, useCallback, useEffect, useId, useRef, useState } from "react";

import api from "@/api";
import { CLOUD_API } from "@/ui.config";
import { formatters } from "@/utils";
import { normalizeUserCode } from "@/utils/cloudEnrollment";
import { Button } from "@components/Button";
import { FieldError, InputFieldWithLabel } from "@components/InputField";
import { m } from "@localizations/messages.js";
import { getLocale } from "@localizations/runtime.js";

export const enrollments = `${CLOUD_API}/devices/enrollments`;
const answerMs = 15_000;

export interface FoundEnrollment {
  userCode: string;
  deviceId: string;
  createdAt: string;
  hasScreen: boolean;
}

// A request to the cloud that gives up by itself after a while. Abort it when
// its answer is no longer wanted, and when it is done.
export function attempt() {
  const request = new AbortController();
  const timer = setTimeout(
    () => request.abort(new DOMException("No answer in time", "TimeoutError")),
    answerMs,
  );
  request.signal.addEventListener("abort", () => clearTimeout(timer));
  return request;
}

const isJson = (answer: Response) => !!answer.headers.get("Content-Type")?.includes("json");

// The cloud gives one answer for a code it does not know and for one that expired.
// It words its own errors as JSON, so any other 404 is a route that it does not have.
export function failure(answer: unknown, route?: "lookup") {
  if (answer instanceof DOMException && answer.name === "TimeoutError")
    return m.cloud_enroll_no_answer();
  if (!(answer instanceof Response)) return m.cloud_enroll_failed({ error: String(answer) });
  if (answer.status === 404 && route === "lookup" && !isJson(answer))
    return m.cloud_enroll_no_lookup();
  if ([400, 404, 422].includes(answer.status)) return m.cloud_enroll_invalid();
  if (answer.status === 409) return m.cloud_enroll_already_adopted();
  if (answer.status === 429) return m.cloud_enroll_rate_limited();
  return m.cloud_enroll_failed({ error: answer.statusText || String(answer.status) });
}

export const clockTime = (date: string) =>
  new Intl.DateTimeFormat(getLocale() || "en-US", { hour: "2-digit", minute: "2-digit" }).format(
    new Date(date),
  );

// The image needs the session cookie, so it is fetched and shown from memory.
// It belongs to one enrollment: another one never shows the picture of the last.
export function useEnrollmentScreen(enrollment: FoundEnrollment | null) {
  const [screen, setScreen] = useState<{ url: string } | "failed" | null>(null);
  const userCode = enrollment?.hasScreen ? enrollment.userCode : null;
  const { deviceId, createdAt } = enrollment ?? {};

  useEffect(() => {
    if (!userCode) return;
    let url = "";
    const request = attempt();
    api
      .GET(`${enrollments}/screen?userCode=${encodeURIComponent(userCode)}`, {
        signal: request.signal,
      })
      .then(async res => {
        const image = res.ok ? await res.blob() : null;
        if (request.signal.aborted) return;
        if (!image?.type.startsWith("image/")) return setScreen("failed");
        url = URL.createObjectURL(image);
        setScreen({ url });
      })
      .catch(e => {
        if (request.signal.reason === "left") return;
        console.error(e);
        setScreen("failed");
      })
      .finally(() => request.abort("left"));
    return () => {
      request.abort("left");
      if (url) URL.revokeObjectURL(url);
      setScreen(null);
    };
  }, [userCode, deviceId, createdAt]);

  // For an image that arrived and cannot be drawn.
  const broken = useCallback(() => setScreen("failed"), []);
  return {
    url: screen && screen !== "failed" ? screen.url : null,
    failed: screen === "failed",
    broken,
  };
}

export const screenFrame =
  "aspect-video w-full rounded-md bg-black object-contain ring-1 ring-line-strong";

// Stands where a screen image would be.
export function ScreenPlaceholder({ text }: { text: string }) {
  return (
    <div className="grid aspect-video w-full place-items-center rounded-md bg-surface-strong px-2 text-center text-[11px] leading-[14px] text-ink-subtle">
      {text}
    </div>
  );
}

export function AddDeviceByCode({
  open,
  onClose,
  onAdded,
}: {
  open: boolean;
  onClose: () => void;
  onAdded: () => void;
}) {
  const [code, setCode] = useState("");
  const [name, setName] = useState("");
  const [found, setFound] = useState<FoundEnrollment | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [added, setAdded] = useState<string | null>(null);
  const screen = useEnrollmentScreen(found);
  // The lookup or claim whose answer the form waits for.
  const asked = useRef<AbortController | null>(null);
  const headingId = useId();
  const errorId = useId();

  const [wasOpen, setWasOpen] = useState(open);
  if (open !== wasOpen) {
    setWasOpen(open);
    setCode("");
    setName("");
    setFound(null);
    setError(null);
    setBusy(false);
    if (open) setAdded(null);
  }

  // An answer that comes after the form was closed, or opened again, is for nobody.
  useEffect(
    () => () => {
      asked.current?.abort("left");
      asked.current = null;
    },
    [open],
  );

  // Each returns the message for a failure, and nothing when it worked.
  const find = async (request: AbortController) => {
    const userCode = normalizeUserCode(code);
    if (!userCode) return m.cloud_enroll_invalid();
    const res = await api.GET(`${enrollments}/lookup?userCode=${encodeURIComponent(userCode)}`, {
      signal: request.signal,
    });
    if (!res.ok) return failure(res, "lookup");
    const enrollment = (await res.json()) as FoundEnrollment;
    if (asked.current === request) setFound({ ...enrollment, userCode });
  };

  const claim = async (enrollment: FoundEnrollment, request: AbortController) => {
    const res = await api.POST(
      `${enrollments}/claim`,
      { userCode: enrollment.userCode, name: name.trim() || undefined },
      { signal: request.signal },
    );
    if (!res.ok) {
      // The code can expire between the two steps. Ask for it again.
      if (res.status === 404 && asked.current === request) setFound(null);
      return failure(res);
    }
    const device = (await res.json()) as { deviceId: string; name: string | null };
    if (asked.current !== request) return;
    setAdded(device.name || device.deviceId);
    onAdded();
    onClose();
  };

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (busy) return;
    const request = attempt();
    asked.current = request;
    setBusy(true);
    setError(null);
    let problem: string | undefined;
    try {
      problem = await (found ? claim(found, request) : find(request));
    } catch (e) {
      problem = failure(request.signal.aborted ? request.signal.reason : e);
      if (asked.current === request) console.error(e);
    }
    if (asked.current !== request) return;
    asked.current = null;
    request.abort();
    if (problem) setError(problem);
    setBusy(false);
  };

  const alert = (
    <div role="alert" id={errorId} className="empty:hidden">
      {error && <FieldError error={error} />}
    </div>
  );
  const actions = (text: string) => (
    <div className="flex flex-wrap gap-2">
      <Button size="SM" theme="primary" type="submit" text={text} loading={busy} />
      <Button size="SM" theme="light" text={m.cancel()} onClick={onClose} />
    </div>
  );
  const stepNumber = (step: number) => (
    <p className="text-[11px] leading-4 tracking-wider text-ink-subtle uppercase">
      {m.cloud_enroll_step({ step, total: 2 })}
    </p>
  );

  return (
    <>
      {open && (
        <form
          aria-labelledby={headingId}
          onSubmit={submit}
          noValidate
          className="grid gap-3 rounded-xl bg-surface p-4 select-text"
        >
          <h2 id={headingId} className="text-sm leading-5 font-semibold text-ink">
            {m.cloud_enroll_add()}
          </h2>
          {!found ? (
            <>
              {stepNumber(1)}
              <p className="text-[12.5px] leading-[18px] text-ink-subtle">
                {m.cloud_enroll_instructions()}
              </p>
              <div className="max-w-xs">
                <InputFieldWithLabel
                  size="MD"
                  label={m.cloud_enroll_code_label()}
                  description={m.cloud_enroll_code_hint()}
                  className="font-mono"
                  placeholder="BKRT-MQXZ"
                  autoComplete="off"
                  autoCapitalize="characters"
                  spellCheck={false}
                  autoFocus
                  data-1p-ignore
                  value={code}
                  readOnly={busy}
                  aria-invalid={error ? true : undefined}
                  aria-describedby={errorId}
                  onChange={event => {
                    setCode(event.target.value);
                    setError(null);
                  }}
                />
              </div>
              {alert}
              {actions(m.cloud_enroll_find())}
            </>
          ) : (
            <>
              {stepNumber(2)}
              <div className="flex flex-wrap items-start gap-x-5 gap-y-4">
                {screen.url && (
                  <figure className="w-80 max-w-full shrink-0">
                    <img
                      src={screen.url}
                      alt={m.cloud_enroll_screen_alt()}
                      className={screenFrame}
                      onError={screen.broken}
                    />
                    <figcaption className="mt-1 text-[11px] leading-[14px] text-ink-subtle">
                      {m.cloud_enroll_screen_at({ time: clockTime(found.createdAt) })}
                    </figcaption>
                  </figure>
                )}
                {screen.failed && (
                  <div className="w-80 max-w-full shrink-0">
                    <ScreenPlaceholder text={m.cloud_enroll_screen_unavailable()} />
                  </div>
                )}
                <div className="grid min-w-56 flex-1 gap-2.5">
                  <dl className="grid grid-cols-[auto_1fr] gap-x-2 text-[12.5px] leading-5 text-ink-muted">
                    <dt>{m.cloud_enroll_code_label()}</dt>
                    <dd className="font-mono text-ink">{found.userCode}</dd>
                    <dt>{m.cloud_enroll_device_id()}</dt>
                    <dd className="font-mono break-all text-ink">{found.deviceId}</dd>
                  </dl>
                  <p className="-mt-2.5 text-[12.5px] leading-5 text-ink-muted">
                    {m.cloud_enroll_asked({
                      time: formatters.timeAgo(new Date(found.createdAt)) ?? "",
                    })}
                  </p>
                  <InputFieldWithLabel
                    size="MD"
                    label={m.cloud_enroll_name_label()}
                    placeholder={m.register_device_name_placeholder()}
                    autoFocus
                    data-1p-ignore
                    value={name}
                    readOnly={busy}
                    aria-describedby={errorId}
                    onChange={event => setName(event.target.value)}
                  />
                </div>
              </div>
              {alert}
              {actions(m.cloud_enroll_add_device())}
            </>
          )}
        </form>
      )}
      <div role="status" className="empty:hidden">
        {added && (
          <p className="rounded-lg bg-green-600/10 px-3 py-2.5 text-[13px] leading-5 text-green-700 dark:bg-green-400/15 dark:text-green-300">
            {m.cloud_enroll_added({ name: added })}
          </p>
        )}
      </div>
    </>
  );
}
