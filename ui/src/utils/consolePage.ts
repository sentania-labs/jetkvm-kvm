// The console page of the built-in display: a still of the connected
// computer's screen. The device keeps the mode; "off" is what it has out of
// the box.
export const CONSOLE_PAGE_MODES = ["off", "swipe", "rotate"] as const;

export type ConsolePageMode = (typeof CONSOLE_PAGE_MODES)[number];

// The mode in the answer of getConsolePage. A mode that this UI does not
// know reads as "off", so the select never shows a setting it cannot name.
export function consolePageMode(result: unknown): ConsolePageMode {
  const mode = (result as { mode?: unknown } | null | undefined)?.mode;
  return CONSOLE_PAGE_MODES.find(known => known === mode) ?? "off";
}

export interface ConsolePageWriteIo {
  // Sends the mode to the device. Resolves to null when the device has
  // taken it, else to the text of the error. A request that could not be
  // sent is an error too.
  send: (mode: ConsolePageMode) => Promise<string | null>;
  show: (mode: ConsolePageMode) => void;
  succeeded: () => void;
  failed: (error: string) => void;
}

// Writes a mode that the person chose. The select shows the mode only when
// the device has taken it: a mode that was not sent, or that the device
// refused, is not shown, and the person sees the failure.
export async function writeConsolePage(mode: ConsolePageMode, io: ConsolePageWriteIo) {
  let error: string | null;
  try {
    error = await io.send(mode);
  } catch (thrown) {
    error = thrown instanceof Error ? thrown.message : String(thrown);
  }
  if (error !== null) {
    io.failed(error);
    return;
  }
  io.show(mode);
  io.succeeded();
}
