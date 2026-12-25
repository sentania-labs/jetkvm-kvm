import { useCallback, useEffect, useState, type ReactNode } from "react";

import { JsonRpcResponse, useJsonRpc } from "@/hooks/useJsonRpc";
import { formatters } from "@/utils";
import { rpcCall } from "@/utils/dcFirmware";
import {
  DCExtensionStart,
  DCExtensionState,
  DCExtensionValues as Values,
  durationParts,
  energyParts,
  valuesView,
} from "@/utils/dcValues";
import { ConfirmDialog } from "@components/ConfirmDialog";
import { InlineError } from "@components/InlineError";
import { SettingsSection } from "@components/SettingsSection";
import { m } from "@localizations/messages.js";

const pollMs = 2000;
// The KVM may wait for two replies of the extension, and for a round of
// reading that is under way.
const clearLimitMs = 15_000;

const duration = (seconds: number) => {
  const parts = durationParts(seconds);
  switch (parts.unit) {
    case "days":
      return m.dc_values_duration_days({ days: parts.days, hours: parts.hours });
    case "hours":
      return m.dc_values_duration_hours({ hours: parts.hours, minutes: parts.minutes });
    case "minutes":
      return m.dc_values_duration_minutes({ minutes: parts.minutes });
    default:
      return m.dc_values_duration_seconds({ seconds: parts.seconds });
  }
};

const time = (at: string) =>
  formatters.date(new Date(at), {
    year: undefined,
    month: "short",
    hour: "numeric",
    minute: "2-digit",
  });

const volts = (value: number | null) =>
  value === null
    ? m.dc_values_unknown()
    : `${value.toFixed(2)}\u00a0${m.dc_power_control_voltage_unit()}`;

const current = (values: Values) => {
  if (values.maxCurrent === null) return m.dc_values_unknown();
  const text = `${values.maxCurrent.toFixed(2)}\u00a0${m.dc_power_control_current_unit()}`;
  return values.maxCurrentIsLimit ? m.dc_values_or_more({ value: text }) : text;
};

const energy = (wattHours: number | null) => {
  if (wattHours === null) return m.dc_values_unknown();
  const { value, unit } = energyParts(wattHours);
  return `${value}\u00a0${unit}`;
};

const powerOn = ({ lastPowerOn, loadThreshold, loadSeconds }: Values) => {
  switch (lastPowerOn?.result) {
    case "waiting":
      return m.dc_values_power_on_waiting();
    case "confirmed":
      return m.dc_values_power_on_confirmed();
    case "unconfirmed":
      return m.dc_values_power_on_unconfirmed({
        seconds: loadSeconds,
        milliamps: Math.round(loadThreshold * 1000),
      });
    default:
      return m.dc_values_unknown();
  }
};

const install = (values: Values) => {
  switch (values.lastInstall?.result) {
    case "none":
      return m.dc_values_install_none();
    case "jump":
      return m.dc_values_install_jump();
    case "finished":
      return m.dc_values_install_finished();
    case "failed":
      return m.dc_values_install_failed();
    default:
      return m.dc_values_unknown();
  }
};

const startKind = (kind: DCExtensionStart["kind"]) => {
  switch (kind) {
    case "power":
      return m.dc_values_start_power();
    case "run":
      return m.dc_values_start_run();
    case "watchdog":
      return m.dc_values_start_watchdog();
    case "jump":
      return m.dc_values_start_jump();
    default:
      return m.dc_values_start_other();
  }
};

const ranBefore = ({ kind, ranSeconds }: DCExtensionStart) => {
  if (ranSeconds === null) return null;
  return kind === "jump"
    ? m.dc_values_ran_before({ duration: duration(ranSeconds) })
    : m.dc_values_ran_at_least_before({ duration: duration(ranSeconds) });
};

function Row({
  name,
  id,
  note,
  children,
}: {
  name: string;
  id: string;
  note?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className="flex items-start justify-between gap-x-4">
      <dt className="min-w-0 text-[13px] leading-5 text-ink-subtle">{name}</dt>
      <dd className="text-right text-[13px] leading-5 font-medium text-ink tabular-nums">
        <span data-testid={`dc-values-${id}`}>{children}</span>
        {note && (
          <span className="block text-xs leading-4 font-normal text-ink-subtle">{note}</span>
        )}
      </dd>
    </div>
  );
}

function ValueRows({ values }: { values: Values }) {
  return (
    <>
      <dl className="space-y-2" data-testid="dc-values-list">
        <Row id="min-voltage" name={m.dc_values_min_voltage()}>
          {volts(values.minVoltage)}
        </Row>
        <Row id="max-voltage" name={m.dc_values_max_voltage()}>
          {volts(values.maxVoltage)}
        </Row>
        <Row id="max-current" name={m.dc_values_max_current()}>
          {current(values)}
        </Row>
        <Row
          id="sags"
          name={m.dc_values_sags()}
          note={
            values.sagNow ? (
              <span className="text-danger-ink">{m.dc_values_sag_now()}</span>
            ) : (
              values.lastSagAt && m.dc_values_last_at({ time: time(values.lastSagAt) })
            )
          }
        >
          {values.sags ?? m.dc_values_unknown()}
        </Row>
        <Row
          id="energy"
          name={m.dc_values_energy()}
          note={
            values.energySeconds !== null &&
            m.dc_values_measured_for({ duration: duration(values.energySeconds) })
          }
        >
          {energy(values.energyWh)}
        </Row>
        <Row
          id="power-on"
          name={m.dc_values_power_on()}
          note={values.lastPowerOn?.at && time(values.lastPowerOn.at)}
        >
          {powerOn(values)}
        </Row>
        <Row id="last-install" name={m.dc_values_last_install()}>
          {install(values)}
        </Row>
        <Row id="cold-starts" name={m.dc_values_cold_starts()}>
          {values.coldStarts ?? m.dc_values_unknown()}
        </Row>
      </dl>
      {values.recentStarts.length > 0 && (
        <div className="space-y-2" data-testid="dc-values-starts">
          <h3 className="text-[13px] leading-5 font-medium text-ink">
            {m.dc_values_recent_starts()}
          </h3>
          <ul className="space-y-2">
            {values.recentStarts.map(start => (
              <li
                key={start.number}
                className="flex items-start justify-between gap-x-4 text-[13px] leading-5"
              >
                <span className="min-w-0 text-ink">
                  {startKind(start.kind)}
                  <span className="block text-xs leading-4 text-ink-subtle">
                    {ranBefore(start)}
                  </span>
                </span>
                <span className="shrink-0 text-right text-ink-subtle tabular-nums">
                  {start.at ? time(start.at) : m.dc_values_time_unknown()}
                </span>
              </li>
            ))}
          </ul>
        </div>
      )}
    </>
  );
}

export function DCExtensionValues({ updating }: { updating: boolean }) {
  const { send } = useJsonRpc();
  const [state, setState] = useState<DCExtensionState | null>(null);
  const [confirming, setConfirming] = useState(false);
  const [clearing, setClearing] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const refresh = useCallback(() => {
    send("getDCExtensionValues", {}, (resp: JsonRpcResponse) => {
      // A KVM without this method shows the power control as before.
      if (!("error" in resp)) setState(resp.result as DCExtensionState);
    });
  }, [send]);

  useEffect(() => {
    refresh();
    const interval = setInterval(refresh, pollMs);
    return () => clearInterval(interval);
  }, [refresh]);

  const clear = async () => {
    setConfirming(false);
    setError(null);
    setClearing(true);
    try {
      await rpcCall(send, "clearDCExtensionValues", {}, clearLimitMs, m.dc_firmware_no_reply());
    } catch (cause) {
      setError(m.dc_values_clear_error({ error: (cause as Error).message }));
    } finally {
      setClearing(false);
      refresh();
    }
  };

  if (!state) return null;
  const view = valuesView(state);
  const line = {
    values: null,
    waiting: m.dc_values_waiting(),
    "needs-firmware": m.dc_values_needs_firmware(),
    incompatible: m.dc_values_incompatible(),
  }[view];

  return (
    <SettingsSection
      title={m.dc_values_title()}
      action={
        view === "values"
          ? {
              text: m.dc_values_clear(),
              onClick: () => setConfirming(true),
              disabled: clearing || updating,
            }
          : undefined
      }
    >
      {line && (
        <p data-testid="dc-values-none" className="text-[12.5px] leading-5 text-ink-subtle">
          {line}
        </p>
      )}
      {view === "values" && state.values && <ValueRows values={state.values} />}
      {error && <InlineError text={error} />}
      <ConfirmDialog
        open={confirming}
        onClose={() => setConfirming(false)}
        title={m.dc_values_clear_title()}
        confirmText={m.dc_values_clear()}
        onConfirm={clear}
      />
    </SettingsSection>
  );
}
