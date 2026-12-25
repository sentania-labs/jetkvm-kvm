export type CloudEnrollmentStatus =
  | "idle"
  | "pending"
  | "approved"
  | "rejected"
  | "expired"
  | "failed";

export interface CloudEnrollmentState {
  status: CloudEnrollmentStatus;
  userCode?: string;
  expiresAt?: string;
  error?: string;
  screenSent?: boolean;
  // A cloud that paired the device claims this enrollment itself. Its code is not one to
  // type anywhere.
  byPairing?: boolean;
}

// The cloud compares codes without case and without the dash. A code of the
// usual length is written the way the device shows it.
export function normalizeUserCode(input: string) {
  const code = input.replace(/[\s\u2010-\u2015-]/g, "").toUpperCase();
  return code.length === 8 ? `${code.slice(0, 4)}-${code.slice(4)}` : code;
}

export function secondsLeft(expiresAt: string | undefined, now: number) {
  const left = Math.ceil((Date.parse(expiresAt ?? "") - now) / 1000);
  return Number.isFinite(left) ? Math.max(left, 0) : 0;
}

export function countdown(seconds: number) {
  const pad = (value: number) => String(value).padStart(2, "0");
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const rest = pad(seconds % 60);
  return hours > 0 ? `${hours}:${pad(minutes)}:${rest}` : `${pad(minutes)}:${rest}`;
}

// The name of the cloud a person recognizes: the host of its app, or of its API.
export function cloudHost(appUrl: string, apiUrl: string) {
  for (const url of [appUrl, apiUrl]) {
    try {
      return new URL(url).host;
    } catch {
      // Not a URL, try the next one.
    }
  }
  return apiUrl;
}

// The firmware words a request that never got to the cloud this way. Any other
// error is the cloud's answer, or the device's own refusal to ask.
export function cloudWasReached(error: string | undefined) {
  return !!error && !error.startsWith("failed to reach the cloud");
}
