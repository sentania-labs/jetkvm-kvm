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

export function firmwareFileProblem(
  bytes: Uint8Array,
  maxSize: number,
): "not-firmware" | "too-large" | null {
  if (bytes.length < 16 || firmwareMagic.some((byte, index) => bytes[index] !== byte)) {
    return "not-firmware";
  }
  const limit = maxSize > 0 ? Math.min(maxSize, firmwareFileLimit) : firmwareFileLimit;
  return bytes.length > limit ? "too-large" : null;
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
