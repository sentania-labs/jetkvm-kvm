import ExtensionPopover from "@components/popovers/ExtensionPopover";
import { m } from "@localizations/messages.js";

import { Case, Flow } from "../../Case";
import { click, fill } from "../../play";

const placeholder = (text: string) => `input[placeholder=${JSON.stringify(text)}]`;

export default function ExtensionsLab() {
  return (
    <Flow>
      <Case title="Extensions">
        <ExtensionPopover />
      </Case>

      <Case title="ATX power: off" scenario="atx-power">
        <ExtensionPopover />
      </Case>

      <Case title="ATX power: on" scenario="atx-power-on">
        <ExtensionPopover />
      </Case>

      <Case title="ATX power: disk activity" scenario="atx-disk-activity">
        <ExtensionPopover />
      </Case>

      <Case title="ATX power: not responding" scenario="atx-not-responding">
        <ExtensionPopover />
      </Case>

      <Case title="ATX power: no state" scenario="atx-no-state">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: off" scenario="dc-power">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: on" scenario="dc-power-on">
        <ExtensionPopover />
      </Case>

      <Case
        title="DC power: restore options"
        scenario="dc-power-on"
        play={root => click(root, m.dc_power_control_restore_last_state(), "[role=combobox]")}
      >
        <ExtensionPopover />
      </Case>

      <Case title="DC power: no restore setting" scenario="dc-no-restore">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: stock firmware, no update" scenario="dc-firmware-stock">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: firmware version unknown" scenario="dc-firmware-unknown">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: firmware being sent" scenario="dc-firmware-sending">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: firmware being installed" scenario="dc-firmware-applying">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: firmware updated" scenario="dc-firmware-done">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: firmware update failed" scenario="dc-firmware-failed">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: measured values" scenario="dc-values">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: sag, no load, failed install" scenario="dc-values-attention">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: values after a KVM restart" scenario="dc-values-kvm-restarted">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: values that cannot be read" scenario="dc-values-read-error">
        <ExtensionPopover />
      </Case>

      <Case title="DC power: nothing measured yet" scenario="dc-values-new">
        <ExtensionPopover />
      </Case>

      <Case
        title="DC power: clear the measured values"
        scenario="dc-values"
        play={root => click(root, m.dc_values_clear())}
      >
        <ExtensionPopover />
      </Case>

      <Case title="Serial console" scenario="serial-console">
        <ExtensionPopover />
      </Case>

      <Case title="Serial console: quick commands" scenario="serial-buttons">
        <ExtensionPopover />
      </Case>

      <Case
        title="Serial console: settings"
        scenario="serial-buttons"
        play={root => click(root, m.serial_console_settings())}
      >
        <ExtensionPopover />
      </Case>

      <Case
        title="Serial console: new command"
        scenario="serial-buttons"
        play={async root => {
          await click(root, m.serial_console_add_button());
          await fill(
            root,
            placeholder(m.serial_console_button_editor_label_placeholder()),
            "Boot log",
          );
          await fill(
            root,
            placeholder(m.serial_console_button_editor_command_placeholder()),
            "journalctl -b",
          );
        }}
      >
        <ExtensionPopover />
      </Case>

      <Case
        title="Serial console: edit command"
        scenario="serial-buttons"
        play={root => click(root, m.serial_console_command_edit_named({ label: "Network" }))}
      >
        <ExtensionPopover />
      </Case>
    </Flow>
  );
}
