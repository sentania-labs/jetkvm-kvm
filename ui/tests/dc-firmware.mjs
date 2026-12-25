import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { test } from "node:test";

const source = readFileSync(new URL("../src/utils/dcFirmware.ts", import.meta.url), "utf8");
const {
  canCancelUpdate,
  firmwareChecksum,
  firmwareFileLimit,
  firmwareFileProblem,
  firmwareFileVersion,
  firmwarePieceSize,
  firmwarePieces,
  firmwareSizeLimit,
  isUpdateRunning,
  rpcCall,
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
  oldVersion: "0.2.0-dev202601010000",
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
  assert.equal(firmwareFileProblem(new Uint8Array(400)), "not-firmware");
  assert.equal(firmwareFileProblem(image(8)), "not-firmware");
  assert.equal(firmwareFileProblem(new TextEncoder().encode("JKDX".padEnd(64))), "not-firmware");
  assert.equal(firmwareFileProblem(image(400)), null);
});

test("the version of a file is the full one at 0x30, or the short one of an older file", () => {
  const file = (short, full) => {
    const bytes = image(400);
    bytes.fill(0, 0x1c, 0x2c);
    bytes.set(new TextEncoder().encode(short), 0x1c);
    if (full === null) bytes.fill(0xff, 0x30, 0x50);
    else {
      bytes.fill(0, 0x30, 0x50);
      bytes.set(new TextEncoder().encode(full), 0x30);
    }
    return bytes;
  };
  assert.equal(
    firmwareFileVersion(file("0.2.0-dev", "0.2.0-dev202601010000")),
    "0.2.0-dev202601010000",
  );
  const longest = "0.2.0-dev202601010000-012345678";
  assert.equal(longest.length, 31);
  assert.equal(firmwareFileVersion(file("0.2.0-dev", longest)), longest);
  assert.equal(firmwareFileVersion(file("0.2.0", "0.2.0")), "0.2.0");
  assert.equal(firmwareFileVersion(file("0.2.0", null)), "0.2.0");
  // The start of a file is enough, and garbage is no version.
  assert.equal(
    firmwareFileVersion(file("0.2.0-dev", "0.2.0-dev1").subarray(0, 0x50)),
    "0.2.0-dev1",
  );
  assert.equal(firmwareFileVersion(file("\x01\x02", "\x7f<b>")), null);
  assert.equal(firmwareFileVersion(image(20)), null);
  assert.equal(firmwareFileVersion(new Uint8Array(400)), null);
});

test("a call gives the result of the reply", async () => {
  const send = async (method, params, callback) => {
    callback({ result: { support: "unknown" } });
    return true;
  };
  assert.deepEqual(await rpcCall(send, "x", {}, 1000, noReply), { support: "unknown" });
  const refuse = async (method, params, callback) => {
    callback({ error: { code: -32601, message: "Method not found" } });
    return true;
  };
  await assert.rejects(rpcCall(refuse, "x", {}, 1000, noReply), { code: -32601 });
});

test("the size limit is the smaller of what the extension and the KVM take", () => {
  assert.equal(firmwareSizeLimit(409600), 409600);
  assert.equal(firmwareSizeLimit(0), firmwareFileLimit);
  assert.equal(firmwareSizeLimit(8 * firmwareFileLimit), firmwareFileLimit);
});

test("the checksum is the CRC-32 the KVM computes, as 8 hex digits", () => {
  assert.equal(firmwareChecksum(new TextEncoder().encode("123456789")), "cbf43926");
  assert.equal(firmwareChecksum(new Uint8Array(0)), "00000000");
  // A value with a leading zero keeps its 8 digits.
  assert.equal(firmwareChecksum(new TextEncoder().encode("33")), "0a6216d9");
  assert.match(firmwareChecksum(image(5000)), /^[0-9a-f]{8}$/);
});

const noReply = "The KVM did not answer.";

test("a call ends with the reply", async () => {
  const send = async (method, params, callback) => {
    setTimeout(() => callback({ result: null }), 1);
    return true;
  };
  await rpcCall(send, "startDCFirmwareUpdate", {}, 1000, noReply);
});

test("a call ends with the error of the reply", async () => {
  const send = async (method, params, callback) => {
    callback({ error: { message: "Internal error", data: "the update was cancelled" } });
    return true;
  };
  await assert.rejects(rpcCall(send, "x", {}, 1000, noReply), /the update was cancelled/);
});

test("a call that cannot be sent ends at once", async () => {
  const started = Date.now();
  await assert.rejects(
    rpcCall(async () => false, "x", {}, 5000, noReply),
    /The KVM did not answer/,
  );
  await assert.rejects(
    rpcCall(() => Promise.reject(new Error("closed")), "x", {}, 5000, noReply),
    /The KVM did not answer/,
  );
  assert.ok(Date.now() - started < 1000);
});

test("a call without a reply ends after the limit, and a late reply changes nothing", async () => {
  let late;
  const send = async (method, params, callback) => {
    late = callback;
    return true;
  };
  const started = Date.now();
  await assert.rejects(rpcCall(send, "x", {}, 30, noReply), /The KVM did not answer/);
  assert.ok(Date.now() - started >= 25);
  late({ result: null });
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
