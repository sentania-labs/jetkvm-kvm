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
