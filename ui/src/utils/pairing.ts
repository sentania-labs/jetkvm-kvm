// What one row of "Add by address" is, and what happens to it. No passwords are kept
// here: a row holds only what the screen shows.

export const codeAttempts = 5;
// A KVM shows a new code at most this often.
export const startIntervalMs = 30_000;
// The lengths a KVM takes for its local password, in bytes.
export const minPasswordBytes = 8;
export const maxPasswordBytes = 72;

export interface ProbeAnswer {
  address: string;
  reachable?: boolean;
  supported?: boolean | null;
  authMode?: string | null;
  adopted?: boolean | null;
  pending?: boolean | null;
  isSetup?: boolean | null;
  reason?: string;
}

export type Blocked = "adopted" | "pending" | "unsupported" | "not_allowed" | "other";
export type RowKind = "code" | "password" | "new" | Blocked;

// Why something did not work for a row. The screen has one line for each.
export type Problem =
  | "wrong_password"
  | "wrong_code"
  | "codes_used_up"
  | "code_expired"
  | "adopted"
  | "pending"
  | "unsupported"
  | "not_allowed"
  | "invalid"
  | "rate_limited"
  | "busy"
  | "unreachable"
  | "cloud_unreachable"
  | "cloud_tls"
  | "claim_failed"
  | "timeout"
  | "failed";

export type RowPhase = "idle" | "asking" | "code" | "queued" | "adding" | "added";

export interface Row {
  address: string;
  kind: RowKind;
  phase: RowPhase;
  problem?: Problem;
  // The code the KVM is showing.
  pairing?: { id: string; expiresAt: string; attemptsLeft: number };
  // When the KVM may be asked to show a code again.
  startAfter?: number;
  addedName?: string;
}

export type RowEvent =
  | { type: "ask" }
  | { type: "code"; pairingId: string; expiresAt: string; now: number }
  | { type: "passwordMode" }
  | { type: "startFailed"; problem: Problem; now: number }
  | { type: "queue" }
  | { type: "send" }
  | { type: "added"; name: string }
  | { type: "failed"; problem: Problem; now: number }
  | { type: "tick"; now: number };

const isBlocked = (kind: RowKind): kind is Blocked =>
  kind !== "code" && kind !== "password" && kind !== "new";

export const canAct = (row: Row) => !isBlocked(row.kind) && row.phase === "idle";

function kindOf(answer: ProbeAnswer): RowKind | "silent" {
  const { reason } = answer;
  if (reason === "unreachable") return "silent";
  if (reason) {
    return reason === "adopted" ||
      reason === "pending" ||
      reason === "unsupported" ||
      reason === "not_allowed"
      ? reason
      : "other";
  }
  if (answer.reachable === false) return "silent";
  if (answer.supported === false) return "unsupported";
  if (answer.adopted) return "adopted";
  if (answer.pending) return "pending";
  if (answer.authMode === "password") return "password";
  if (answer.authMode === "noPassword") return "code";
  return answer.authMode === "" ? "new" : "other";
}

// The rows of the addresses that answered, in the order asked, and the addresses
// that did not answer.
export function rowsFromProbe(addresses: string[], answers: ProbeAnswer[]) {
  const byAddress = new Map(answers.map(answer => [answer.address, answer]));
  const rows: Row[] = [];
  const silent: string[] = [];
  for (const address of addresses) {
    const answer = byAddress.get(address);
    const kind = answer ? kindOf(answer) : "silent";
    if (kind === "silent") silent.push(address);
    else rows.push({ address, kind, phase: "idle" });
  }
  return { rows, silent };
}

// Nothing more is tried on this row until it is found again. A KVM with an enrollment
// pending may be busy with another one, so the proof and the pairing are not kept.
const final = (problem: Problem) =>
  problem === "adopted" ||
  problem === "pending" ||
  problem === "unsupported" ||
  problem === "not_allowed"
    ? problem
    : null;

// What was typed that some action of the row can still send.
export const usableSecrets = (row: Row) => ({
  password: row.kind === "password" && row.phase !== "added",
  code: !!row.pairing,
});

const withoutCode = (row: Row, problem: Problem): Row => ({
  ...row,
  phase: "idle",
  pairing: undefined,
  problem,
});

export function step(row: Row, event: RowEvent): Row {
  switch (event.type) {
    case "ask":
      return canAct(row) ? { ...row, phase: "asking", problem: undefined } : row;
    case "code":
      return {
        ...row,
        phase: "code",
        pairing: { id: event.pairingId, expiresAt: event.expiresAt, attemptsLeft: codeAttempts },
        startAfter: event.now + startIntervalMs,
      };
    case "passwordMode":
      return { ...row, kind: "password", phase: "idle", pairing: undefined, problem: undefined };
    case "startFailed": {
      const blocked = final(event.problem);
      return {
        ...withoutCode(row, event.problem),
        kind: blocked ?? row.kind,
        // A KVM that says it was asked too often gets the same wait as after a code.
        startAfter: event.problem === "rate_limited" ? event.now + startIntervalMs : row.startAfter,
      };
    }
    case "queue": {
      const ready = row.kind === "password" ? row.phase === "idle" : row.phase === "code";
      return ready ? { ...row, phase: "queued", problem: undefined } : row;
    }
    case "send":
      return row.phase === "queued" ? { ...row, phase: "adding" } : row;
    case "added":
      return {
        address: row.address,
        kind: row.kind,
        phase: "added",
        addedName: event.name,
      };
    case "failed": {
      const blocked = final(event.problem);
      if (blocked) return { ...withoutCode(row, blocked), kind: blocked };
      if (!row.pairing) return { ...row, phase: "idle", problem: event.problem };
      // The same answer for a password means that this KVM no longer takes a code.
      if (event.problem !== "wrong_code") return { ...row, phase: "code", problem: event.problem };
      // The KVM does not say how many are left, so they are counted here.
      const attemptsLeft = row.pairing.attemptsLeft - 1;
      if (attemptsLeft <= 0) return withoutCode(row, "codes_used_up");
      return {
        ...row,
        phase: "code",
        problem: "wrong_code",
        pairing: { ...row.pairing, attemptsLeft },
      };
    }
    case "tick": {
      if (row.phase === "code" && row.pairing && Date.parse(row.pairing.expiresAt) <= event.now)
        return withoutCode(row, "code_expired");
      if (row.startAfter && row.startAfter <= event.now) return { ...row, startAfter: undefined };
      return row;
    }
  }
}

const problems: Record<string, Problem> = {
  adopted: "adopted",
  pending: "pending",
  unsupported: "unsupported",
  not_allowed: "not_allowed",
  invalid: "invalid",
  rate_limited: "rate_limited",
  busy: "busy",
  unreachable: "unreachable",
  cloud_unreachable: "cloud_unreachable",
  cloud_tls: "cloud_tls",
  claim_failed: "claim_failed",
  timeout: "timeout",
};

// The problem behind an answer of the cloud that is not a success. `error` is the
// code in its body. `proof` says what was sent, to word a refusal of it.
export function problemOf(status: number, error: unknown, proof?: "code" | "password"): Problem {
  const wrong: Problem = proof === "password" ? "wrong_password" : "wrong_code";
  if (error === "wrong_proof") return wrong;
  if (typeof error === "string" && Object.hasOwn(problems, error)) return problems[error];
  if (status === 403) return proof ? wrong : "not_allowed";
  if (status === 409) return "pending";
  if (status === 422) return "invalid";
  if (status === 429) return "rate_limited";
  if (status === 504) return "timeout";
  return "failed";
}

// With one KVM that has a password, the field is on its row. With two or more
// there is one field for all of them.
export const hasSharedPassword = (rows: Row[]) =>
  rows.filter(row => row.kind === "password").length >= 2;

// What is wrong with the password to set on new KVMs, if one was typed.
export function newPasswordProblem(password: string, repeat: string) {
  if (!password && !repeat) return null;
  const bytes = new TextEncoder().encode(password).length;
  if (bytes < minPasswordBytes) return "short";
  if (bytes > maxPasswordBytes) return "long";
  return password === repeat ? null : "mismatch";
}

export function tally(rows: Row[]) {
  const added = rows.filter(row => row.phase === "added");
  const attention = rows.filter(
    row => row.phase !== "added" && (isBlocked(row.kind) || row.problem),
  );
  return {
    added: added.length,
    attention,
    todo: rows.length - added.length - attention.length,
    // The summary shows once something was tried.
    tried: rows.some(row => row.phase === "added" || row.problem),
  };
}

// Runs at most `size` jobs at a time, in the order they came.
export function queue(size: number) {
  let running = 0;
  let waiting: (() => Promise<void>)[] = [];
  const pump = () => {
    while (running < size && waiting.length) {
      const job = waiting.shift()!;
      running++;
      void job().finally(() => {
        running--;
        pump();
      });
    }
  };
  return {
    add(job: () => Promise<void>) {
      waiting.push(job);
      pump();
    },
    // Forgets what has not started, and what it holds.
    clear() {
      waiting = [];
    },
  };
}
