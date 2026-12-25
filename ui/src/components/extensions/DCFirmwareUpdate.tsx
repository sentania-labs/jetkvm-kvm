import { useEffect, useRef, useState } from "react";

import { useJsonRpc } from "@/hooks/useJsonRpc";
import {
  canCancelUpdate,
  DCFirmwareState,
  firmwareChecksum,
  firmwareFileProblem,
  firmwareFileVersion,
  firmwarePieces,
  firmwareSizeLimit,
  firmwareVersionEnd,
  rpcCall,
  isUpdateRunning,
  updatePercent,
} from "@/utils/dcFirmware";
import { Button } from "@components/Button";
import { ConfirmDialog } from "@components/ConfirmDialog";
import { InlineError } from "@components/InlineError";
import { SettingsItem } from "@components/SettingsItem";
import { SettingsSection } from "@components/SettingsSection";
import { m } from "@localizations/messages.js";

const kilobytes = (bytes: number) => Math.round(bytes / 1024);
const replyLimitMs = 10_000;

export function DCFirmwareUpdate({
  firmware,
  refresh,
}: {
  firmware: DCFirmwareState;
  refresh: () => void;
}) {
  const { send } = useJsonRpc();
  const fileInput = useRef<HTMLInputElement>(null);
  const choices = useRef(0);
  const [file, setFile] = useState<File | null>(null);
  const [fileVersion, setFileVersion] = useState<string | null>(null);
  const [confirming, setConfirming] = useState(false);
  const [uploading, setUploading] = useState(false);
  const [cancelling, setCancelling] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const { update } = firmware;
  const running = isUpdateRunning(update);
  const busy = uploading || running;

  useEffect(() => {
    if (!running) {
      setCancelling(false);
      return;
    }
    const interval = setInterval(refresh, 400);
    return () => clearInterval(interval);
  }, [running, refresh]);

  const call = (method: string, params: Record<string, unknown>) =>
    rpcCall(send, method, params, replyLimitMs, m.dc_firmware_no_reply());

  // The version is read before the update can be confirmed. A file that cannot
  // be read has none, and the update says why it does not start.
  const choose = async (chosen: File | null) => {
    setFile(null);
    setFileVersion(null);
    setError(null);
    if (!chosen) return;
    const choice = ++choices.current;
    const head = await chosen
      .slice(0, firmwareVersionEnd)
      .arrayBuffer()
      .catch(() => new ArrayBuffer(0));
    if (choice !== choices.current) return;
    setFileVersion(firmwareFileVersion(new Uint8Array(head)));
    setFile(chosen);
  };

  const start = async () => {
    setConfirming(false);
    if (!file) return;
    setError(null);
    if (file.size > firmwareSizeLimit(firmware.maxSize)) {
      setError(m.dc_firmware_file_too_large());
      return;
    }
    setUploading(true);
    try {
      const bytes = new Uint8Array(await file.arrayBuffer());
      if (firmwareFileProblem(bytes)) {
        setError(m.dc_firmware_not_a_firmware_file());
        return;
      }
      for (const piece of firmwarePieces(bytes)) {
        await call("uploadDCFirmwareChunk", piece);
      }
      await call("startDCFirmwareUpdate", {
        size: bytes.length,
        crc32: firmwareChecksum(bytes),
      });
      setFile(null);
    } catch (cause) {
      setError(m.dc_firmware_start_error({ error: (cause as Error).message }));
    } finally {
      setUploading(false);
      // Also after a failure: a start whose reply was lost may be running.
      refresh();
    }
  };

  const cancel = () => {
    setCancelling(true);
    call("cancelDCFirmwareUpdate", {})
      .then(refresh)
      .catch((cause: Error) => {
        setCancelling(false);
        // An update that ended in the meantime has nothing left to cancel.
        refresh();
        setError(m.dc_firmware_cancel_error({ error: cause.message }));
      });
  };

  const phaseText = () => {
    if (uploading || !update) return m.dc_firmware_phase_uploading();
    switch (update.phase) {
      case "checking":
        return m.dc_firmware_phase_checking();
      case "sending":
        return m.dc_firmware_phase_sending({
          sent: kilobytes(update.bytesSent),
          total: kilobytes(update.bytesTotal),
        });
      case "verifying":
        return m.dc_firmware_phase_verifying();
      default:
        return m.dc_firmware_phase_applying();
    }
  };
  const percent = uploading || !update ? 0 : updatePercent(update);
  const version = (value: string | undefined) => value || m.dc_firmware_version_unknown();

  return (
    <SettingsSection title={m.dc_firmware_title()}>
      <SettingsItem size="SM" title={m.dc_firmware_version()}>
        <span
          data-testid="dc-firmware-version"
          className="text-[13px] leading-5 font-medium text-ink tabular-nums"
        >
          {version(firmware.version)}
        </span>
      </SettingsItem>

      {firmware.support === "unsupported" && !busy && (
        <p data-testid="dc-firmware-needs-usb" className="text-[12.5px] leading-5 text-ink-subtle">
          {m.dc_firmware_needs_usb_update()}
        </p>
      )}

      {firmware.support === "supported" && !busy && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <input
            ref={fileInput}
            type="file"
            accept=".upd"
            className="hidden"
            data-testid="dc-firmware-file"
            onChange={event => {
              const chosen = event.target.files?.[0] ?? null;
              event.target.value = "";
              void choose(chosen);
            }}
          />
          <div className="flex min-w-0 items-center gap-2">
            <Button
              size="SM"
              theme="light"
              text={m.dc_firmware_choose_file()}
              onClick={() => fileInput.current?.click()}
            />
            <span className="min-w-0 text-[12.5px] leading-5 text-ink-subtle">
              <span className="block truncate">{file ? file.name : m.dc_firmware_no_file()}</span>
              {fileVersion && (
                <span data-testid="dc-firmware-file-version" className="block break-all">
                  {m.dc_firmware_file_version({ version: fileVersion })}
                </span>
              )}
            </span>
          </div>
          <Button
            size="SM"
            theme="primary"
            text={m.dc_firmware_update_button()}
            disabled={!file}
            data-testid="dc-firmware-update"
            onClick={() => setConfirming(true)}
          />
        </div>
      )}

      {busy && (
        <div className="space-y-2" data-testid="dc-firmware-progress">
          <div className="flex items-center justify-between gap-x-3">
            <p className="min-w-0 text-[13px] leading-5 text-ink">{phaseText()}</p>
            {!uploading && canCancelUpdate(update) && (
              <div className="shrink-0">
                <Button
                  size="XS"
                  theme="light"
                  text={m.cancel()}
                  disabled={cancelling}
                  onClick={cancel}
                />
              </div>
            )}
          </div>
          <div
            role="progressbar"
            aria-label={m.dc_firmware_progress_label()}
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={percent}
            className="h-1 overflow-hidden rounded-full bg-line-strong"
          >
            <div
              className="h-full rounded-full bg-accent transition-[width] duration-500 ease-linear motion-reduce:transition-none"
              style={{ width: `${percent}%` }}
            />
          </div>
        </div>
      )}

      {!busy && update?.phase === "done" && (
        <p
          role="status"
          data-testid="dc-firmware-result"
          className="text-[13px] leading-5 text-ink"
        >
          {update.newVersion && update.newVersion === update.oldVersion
            ? m.dc_firmware_done_same_version({ version: update.newVersion })
            : m.dc_firmware_done({
                oldVersion: version(update.oldVersion),
                newVersion: version(update.newVersion),
              })}
        </p>
      )}
      {!busy && update?.phase === "failed" && (
        <div data-testid="dc-firmware-result">
          <InlineError text={m.dc_firmware_failed({ error: update.error ?? m.unknown_error() })} />
        </div>
      )}
      {error && <InlineError text={error} />}

      <ConfirmDialog
        open={confirming}
        onClose={() => setConfirming(false)}
        title={
          firmware.version
            ? m.dc_firmware_confirm_title({ version: firmware.version })
            : m.dc_firmware_confirm_title_unknown()
        }
        description={fileVersion && m.dc_firmware_file_version({ version: fileVersion })}
        confirmText={m.dc_firmware_update_button()}
        onConfirm={start}
      />
    </SettingsSection>
  );
}
