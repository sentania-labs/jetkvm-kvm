// The addresses a person types for "Add by address": single IPv4 addresses, ranges
// (a.b.c.10-40 or a.b.c.d-e.f.g.h) and CIDR blocks, separated by spaces, commas or
// semicolons.

// The cloud takes at most this many addresses in one call.
export const maxAddresses = 256;

export type AddressList =
  // `addresses` is empty when there are more than the cloud takes.
  | { count: number; addresses: string[]; invalid?: undefined }
  | { invalid: string; count?: undefined; addresses?: undefined };

const toNumber = (text: string) => {
  // No leading zeros: some read "010" as octal, and the cloud takes neither.
  const octets = /^(0|[1-9]\d{0,2})\.(0|[1-9]\d{0,2})\.(0|[1-9]\d{0,2})\.(0|[1-9]\d{0,2})$/.exec(
    text,
  );
  if (!octets || octets.slice(1).some(octet => Number(octet) > 255)) return null;
  return octets.slice(1).reduce((sum, octet) => sum * 256 + Number(octet), 0);
};

const toAddress = (value: number) =>
  [24, 16, 8, 0].map(shift => Math.floor(value / 2 ** shift) % 256).join(".");

// The first and last address that one part of the text names.
function span(part: string): [number, number] | null {
  const block = /^([\d.]+)\/(0|[1-9]\d?)$/.exec(part);
  if (block) {
    const address = toNumber(block[1]);
    const bits = Number(block[2]);
    if (address === null || bits > 32) return null;
    const size = 2 ** (32 - bits);
    const first = Math.floor(address / size) * size;
    return [first, first + size - 1];
  }
  const [from, to, ...more] = part.split("-");
  if (more.length) return null;
  const first = toNumber(from);
  if (first === null) return null;
  if (to === undefined) return [first, first];
  // A number alone replaces the last one of the first address.
  const last = /^(0|[1-9]\d{0,2})$/.test(to)
    ? Number(to) <= 255
      ? first - (first % 256) + Number(to)
      : null
    : toNumber(to);
  return last === null || last < first ? null : [first, last];
}

export function parseAddresses(text: string): AddressList {
  const parts = text
    .replace(/[\u2010-\u2015]/g, "-")
    .replace(/\s*([-/])\s*/g, "$1")
    .split(/[\s,;]+/)
    .filter(Boolean);
  const spans: [number, number][] = [];
  for (const part of parts) {
    const named = span(part);
    if (!named) return { invalid: part };
    spans.push(named);
  }

  // Merged, so an address that is named twice is counted and asked once.
  spans.sort((a, b) => a[0] - b[0]);
  const merged: [number, number][] = [];
  for (const [first, last] of spans) {
    const previous = merged.at(-1);
    if (previous && first <= previous[1] + 1) previous[1] = Math.max(previous[1], last);
    else merged.push([first, last]);
  }

  const count = merged.reduce((sum, [first, last]) => sum + last - first + 1, 0);
  const addresses: string[] = [];
  if (count <= maxAddresses)
    for (const [first, last] of merged)
      for (let value = first; value <= last; value++) addresses.push(toAddress(value));
  return { count, addresses };
}
