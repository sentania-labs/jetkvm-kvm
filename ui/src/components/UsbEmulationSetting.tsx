import { useCallback, useEffect, useState } from "react";

import notifications from "@/notifications";
import { UsbReconnectFailure, runUsbReconnect } from "@/utils/usbReconnect";
import { Button } from "@components/Button";
import { SettingsItem } from "@components/SettingsItem";
import { SettingsSection } from "@components/SettingsSection";
import { JsonRpcResponse, useJsonRpc } from "@hooks/useJsonRpc";
import { m } from "@localizations/messages.js";

const reconnectFailureText: Record<UsbReconnectFailure, () => string> = {
  busy: m.usb_reconnect_error_busy,
  cooldown: m.usb_reconnect_error_cooldown,
  emulation_off: m.usb_reconnect_error_emulation_off,
  medium_mounted: m.usb_reconnect_error_medium_mounted,
  shutting_down: m.usb_reconnect_error_shutting_down,
  rebind_limit: m.usb_reconnect_error_rebind_limit,
  not_enumerated: m.usb_reconnect_error_not_enumerated,
  no_reply: m.usb_reconnect_error_no_reply,
};

export function UsbEmulationSetting() {
  const { send } = useJsonRpc();
  // enabled: the controller is bound. emulationOn: USB emulation is asked
  // for. They differ when the controller came unbound by itself.
  const [enabled, setEnabled] = useState(false);
  const [emulationOn, setEmulationOn] = useState(false);
  const [reconnecting, setReconnecting] = useState(false);

  const load = useCallback(() => {
    send("getUsbEmulationState", {}, (resp: JsonRpcResponse) => {
      if ("error" in resp) return;
      setEnabled(resp.result as boolean);
    });
    send("getUsbEmulationSetting", {}, (resp: JsonRpcResponse) => {
      if ("error" in resp) return;
      setEmulationOn(resp.result as boolean);
    });
  }, [send]);

  useEffect(load, [load]);

  const toggle = () => {
    const next = !enabled;
    send("setUsbEmulationState", { enabled: next }, (resp: JsonRpcResponse) => {
      if ("error" in resp) {
        const error = resp.error.data || m.unknown_error();
        notifications.error(
          next
            ? m.advanced_error_usb_emulation_enable({ error })
            : m.advanced_error_usb_emulation_disable({ error }),
        );
        return;
      }
      setEnabled(next);
      load();
    });
  };

  const reconnect = () => {
    setReconnecting(true);
    runUsbReconnect(
      onReply => send("reconnectUsb", {}, onReply),
      outcome => {
        setReconnecting(false);
        load();
        if (outcome.ok) {
          notifications.success(m.usb_reconnect_success());
        } else if (outcome.failure) {
          notifications.error(reconnectFailureText[outcome.failure]());
        } else {
          notifications.error(
            m.usb_reconnect_error({ error: outcome.detail || m.unknown_error() }),
          );
        }
      },
    );
  };

  return (
    <SettingsSection>
      <SettingsItem
        title={m.advanced_usb_emulation_title()}
        description={m.advanced_usb_emulation_description()}
        action={
          <Button
            size="SM"
            theme="light"
            text={enabled ? m.advanced_disable_usb_emulation() : m.advanced_enable_usb_emulation()}
            onClick={toggle}
          />
        }
      />
      <SettingsItem
        title={m.usb_reconnect_title()}
        description={m.usb_reconnect_description()}
        action={
          <Button
            size="SM"
            theme="light"
            text={m.usb_reconnect_button()}
            loading={reconnecting}
            disabled={!emulationOn}
            onClick={reconnect}
          />
        }
      />
    </SettingsSection>
  );
}
