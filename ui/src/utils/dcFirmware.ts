export type DCFirmwarePhase = "checking" | "sending" | "verifying" | "applying" | "done" | "failed";

export interface DCFirmwareUpdate {
  phase: DCFirmwarePhase;
  bytesSent: number;
  bytesTotal: number;
  error?: string;
  oldVersion: string;
  newVersion?: string;
}

export interface DCFirmwareState {
  version: string;
  support: "unknown" | "supported" | "unsupported";
  maxSize: number;
  update: DCFirmwareUpdate | null;
}

// A piece and its JSON-RPC envelope stay well under the 64 KB that every
// WebRTC data channel carries in one message.
export const firmwarePieceSize = 12 * 1024;
export const firmwareFileLimit = 1024 * 1024;

const firmwareMagic = [0x4a, 0x4b, 0x44, 0x43]; // "JKDC"

// The size is known before the file is read, so a file that is too large is
// never loaded into memory.
export function firmwareSizeLimit(maxSize: number) {
  return maxSize > 0 ? Math.min(maxSize, firmwareFileLimit) : firmwareFileLimit;
}

export function firmwareFileProblem(bytes: Uint8Array): "not-firmware" | null {
  if (bytes.length < 16 || firmwareMagic.some((byte, index) => bytes[index] !== byte)) {
    return "not-firmware";
  }
  return null;
}

// The version a firmware file names. The field at 0x30 holds the whole of it,
// zero terminated; files from before that field have other bytes there and
// a version of up to 16 characters at 0x1c, which is cut short in a file that
// has both. It is only shown: nothing is decided by it.
export const firmwareVersionEnd = 0x50;

export function firmwareFileVersion(bytes: Uint8Array): string | null {
  if (firmwareFileProblem(bytes)) return null;
  const text = (offset: number, size: number, terminated: boolean) => {
    const field = bytes.subarray(offset, offset + size);
    const zero = field.indexOf(0);
    if (field.length < size || (zero < 0 && terminated)) return null;
    const value = String.fromCharCode(...(zero < 0 ? field : field.subarray(0, zero)));
    return /^\d[\x21-\x7e]*$/.test(value) ? value : null;
  };
  return text(0x30, 32, true) ?? text(0x1c, 16, false);
}

let crcTable: Uint32Array | null = null;

// CRC-32 (IEEE 802.3, as zlib) of the file, as the 8 hex digits the KVM
// compares with what it received.
export function firmwareChecksum(bytes: Uint8Array) {
  if (!crcTable) {
    crcTable = new Uint32Array(256);
    for (let index = 0; index < 256; index++) {
      let value = index;
      for (let bit = 0; bit < 8; bit++) {
        value = value & 1 ? (value >>> 1) ^ 0xedb88320 : value >>> 1;
      }
      crcTable[index] = value >>> 0;
    }
  }
  let crc = 0xffffffff;
  for (const byte of bytes) crc = crcTable[(crc ^ byte) & 0xff] ^ (crc >>> 8);
  return ((crc ^ 0xffffffff) >>> 0).toString(16).padStart(8, "0");
}

interface RpcReply {
  result?: unknown;
  error?: { code?: number; data?: unknown; message: string };
}

type RpcSend = (
  method: string,
  params: unknown,
  callback: (reply: RpcReply) => void,
) => Promise<boolean>;

// One RPC call that always ends: with the reply, or with an error when the
// request cannot be sent or no reply arrives in time.
export function rpcCall(
  send: RpcSend,
  method: string,
  params: unknown,
  limitMs: number,
  noReply: string,
) {
  return new Promise<unknown>((resolve, reject) => {
    let ended = false;
    const end = (error?: string, result?: unknown, code?: number) => {
      if (ended) return;
      ended = true;
      clearTimeout(timer);
      if (error === undefined) resolve(result);
      else reject(Object.assign(new Error(error), { code }));
    };
    const timer = setTimeout(() => end(noReply), limitMs);
    send(method, params, reply => {
      const { error } = reply;
      if (!error) end(undefined, reply.result);
      else {
        const text = (typeof error.data === "string" && error.data) || error.message || noReply;
        end(text, undefined, error.code);
      }
    }).then(
      sent => {
        if (!sent) end(noReply);
      },
      () => end(noReply),
    );
  });
}

export function firmwarePieces(bytes: Uint8Array, pieceSize = firmwarePieceSize) {
  const pieces: { offset: number; data: string }[] = [];
  for (let offset = 0; offset < bytes.length; offset += pieceSize) {
    let binary = "";
    for (const byte of bytes.subarray(offset, offset + pieceSize)) {
      binary += String.fromCharCode(byte);
    }
    pieces.push({ offset, data: btoa(binary) });
  }
  return pieces;
}

export const isUpdateRunning = (update: DCFirmwareUpdate | null | undefined) =>
  !!update && update.phase !== "done" && update.phase !== "failed";

// The extension installs the firmware from "applying" on, and cannot go back.
export const canCancelUpdate = (update: DCFirmwareUpdate | null | undefined) =>
  isUpdateRunning(update) && update?.phase !== "applying";

// The bar follows the bytes on the serial link, which is nearly all of the
// time an update takes; the steps after it show a full bar.
export function updatePercent(update: DCFirmwareUpdate) {
  if (update.phase === "checking") return 0;
  if (update.phase === "verifying" || update.phase === "applying" || update.phase === "done") {
    return 100;
  }
  if (update.bytesTotal <= 0) return 0;
  return Math.max(0, Math.min(100, Math.round((update.bytesSent / update.bytesTotal) * 100)));
}
