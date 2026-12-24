import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { test } from "node:test";

const source = readFileSync(new URL("../src/utils/dcFirmware.ts", import.meta.url), "utf8");
const {
  canCancelUpdate,
  firmwareFileLimit,
  firmwareFileProblem,
  firmwarePieceSize,
  firmwarePieces,
  isUpdateRunning,
  updatePercent,
} = await import(
  `data:text/javascript;base64,${Buffer.from(stripTypeScriptTypes(source)).toString("base64")}`
);

function image(size) {
  const bytes = new Uint8Array(size);
  bytes.set([0x4a, 0x4b, 0x44, 0x43, 1, 0, 0, 0]);
  for (let i = 16; i < size; i++) bytes[i] = (i * 7) % 256;
  return bytes;
}

const update = (phase, bytesSent = 0, bytesTotal = 1000) => ({
  phase,
  bytesSent,
  bytesTotal,
  oldVersion: "0.3.0",
});

test("the pieces carry the whole file in order and decode to the same bytes", () => {
  const bytes = image(firmwarePieceSize * 2 + 345);
  const pieces = firmwarePieces(bytes);
  assert.deepEqual(
    pieces.map(piece => piece.offset),
    [0, firmwarePieceSize, firmwarePieceSize * 2],
  );
  const decoded = Buffer.concat(pieces.map(piece => Buffer.from(piece.data, "base64")));
  assert.deepEqual(new Uint8Array(decoded), bytes);
});

test("a piece with its envelope fits one data channel message", () => {
  const [piece] = firmwarePieces(image(firmwarePieceSize));
  const message = JSON.stringify({
    jsonrpc: "2.0",
    method: "uploadDCFirmwareChunk",
    params: { offset: 1048576, data: piece.data },
    id: 123456,
  });
  assert.ok(message.length < 32 * 1024, `message of ${message.length} bytes`);
});

test("a file that is exactly one piece gives one piece, an empty file none", () => {
  assert.equal(firmwarePieces(image(firmwarePieceSize)).length, 1);
  assert.equal(firmwarePieces(new Uint8Array(0)).length, 0);
});

test("a file without the firmware header is refused before the upload", () => {
  assert.equal(firmwareFileProblem(new Uint8Array(400), 409600), "not-firmware");
  assert.equal(firmwareFileProblem(image(8), 409600), "not-firmware");
  assert.equal(
    firmwareFileProblem(new TextEncoder().encode("JKDX".padEnd(64)), 409600),
    "not-firmware",
  );
  assert.equal(firmwareFileProblem(image(400), 409600), null);
});

test("a file larger than the extension or the KVM takes is refused", () => {
  assert.equal(firmwareFileProblem(image(409601), 409600), "too-large");
  assert.equal(firmwareFileProblem(image(409600), 409600), null);
  assert.equal(firmwareFileProblem(image(firmwareFileLimit + 1), 0), "too-large");
  assert.equal(
    firmwareFileProblem(image(firmwareFileLimit + 1), 8 * firmwareFileLimit),
    "too-large",
  );
});

test("an update runs until it is done or failed", () => {
  assert.equal(isUpdateRunning(null), false);
  for (const phase of ["checking", "sending", "verifying", "applying"]) {
    assert.equal(isUpdateRunning(update(phase)), true, phase);
  }
  assert.equal(isUpdateRunning(update("done")), false);
  assert.equal(isUpdateRunning(update("failed")), false);
});

test("an update can be cancelled until the extension installs it", () => {
  for (const phase of ["checking", "sending", "verifying"]) {
    assert.equal(canCancelUpdate(update(phase)), true, phase);
  }
  for (const phase of ["applying", "done", "failed"]) {
    assert.equal(canCancelUpdate(update(phase)), false, phase);
  }
  assert.equal(canCancelUpdate(null), false);
});

test("the bar follows the bytes sent and is full once they are all sent", () => {
  assert.equal(updatePercent(update("checking", 0)), 0);
  assert.equal(updatePercent(update("sending", 0)), 0);
  assert.equal(updatePercent(update("sending", 256)), 26);
  assert.equal(updatePercent(update("sending", 1000)), 100);
  assert.equal(updatePercent(update("sending", 5, 0)), 0);
  assert.equal(updatePercent(update("verifying", 1000)), 100);
  assert.equal(updatePercent(update("applying", 1000)), 100);
  assert.equal(updatePercent(update("done", 1000)), 100);
  assert.equal(updatePercent(update("failed", 256)), 26);
});
