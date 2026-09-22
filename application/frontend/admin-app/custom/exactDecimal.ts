// Exact decimals as strings and BigInt: no amount passes through Number for validation, totals, labels or payloads.

const MAX_DIGITS = 512;

type DecimalParts = {
  coefficient: bigint;
  scale: number;
};

function parseExactDecimal(value: unknown): DecimalParts {
  const raw = String(value ?? "").trim();
  if (!raw || raw.length > MAX_DIGITS + 3) {
    throw new Error("invalid decimal value");
  }

  const match = /^([+-]?)(?:(\d+)(?:\.(\d*))?|\.(\d+))$/.exec(raw);
  if (!match) throw new Error("invalid decimal value");

  const negative = match[1] === "-";
  const whole = match[2] ?? "0";
  let fractional = match[3] ?? match[4] ?? "";
  let digits = `${whole}${fractional}`.replace(/^0+/, "") || "0";
  if (digits.length > MAX_DIGITS) throw new Error("decimal value is too large");

  while (fractional.endsWith("0")) {
    fractional = fractional.slice(0, -1);
    digits = digits.slice(0, -1) || "0";
  }

  let coefficient = BigInt(digits);
  if (negative && coefficient !== 0n) coefficient = -coefficient;
  return { coefficient, scale: fractional.length };
}

function formatParts(parts: DecimalParts): string {
  if (parts.coefficient === 0n) return "0";

  let coefficient = parts.coefficient;
  let scale = parts.scale;
  while (scale > 0 && coefficient % 10n === 0n) {
    coefficient /= 10n;
    scale -= 1;
  }

  const negative = coefficient < 0n;
  let digits = (negative ? -coefficient : coefficient).toString();
  if (scale > 0) {
    digits = digits.padStart(scale + 1, "0");
    const split = digits.length - scale;
    digits = `${digits.slice(0, split)}.${digits.slice(split)}`;
  }
  return negative ? `-${digits}` : digits;
}

export function canonicalExactDecimal(value: unknown): string {
  return formatParts(parseExactDecimal(value));
}

export function addExactDecimals(left: unknown, right: unknown): string {
  const a = parseExactDecimal(left);
  const b = parseExactDecimal(right);
  const scale = Math.max(a.scale, b.scale);
  const aCoefficient = a.coefficient * 10n ** BigInt(scale - a.scale);
  const bCoefficient = b.coefficient * 10n ** BigInt(scale - b.scale);
  return formatParts({ coefficient: aCoefficient + bCoefficient, scale });
}

// Exact: scales add (18 + 8 = 26 places). Rounding happens only at display, never in arithmetic.
export function multiplyExactDecimals(left: unknown, right: unknown): string {
  const a = parseExactDecimal(left);
  const b = parseExactDecimal(right);
  return formatParts({
    coefficient: a.coefficient * b.coefficient,
    scale: a.scale + b.scale,
  });
}

export function absExactDecimal(value: unknown): string {
  const parts = parseExactDecimal(value);
  if (parts.coefficient < 0n) parts.coefficient = -parts.coefficient;
  return formatParts(parts);
}

export function isPositiveExactDecimal(value: unknown): boolean {
  try {
    return parseExactDecimal(value).coefficient > 0n;
  } catch {
    return false;
  }
}

const DISPLAY_DECIMALS = 8;

export const USD_DECIMALS = 2;

const smallestShown = (decimals: number) => `0.${"0".repeat(decimals - 1)}1`;

export type FormattedAmount = {
  text: string;
  /** The full value, unrounded and ungrouped — belongs in a title/tooltip. */
  exact: string;
  truncated: boolean;
};

// Truncates, never rounds up, and a tiny non-zero value shows as "<0.00…1", never as 0.
export function formatAssetAmount(
  value: unknown,
  displayDecimals: number = DISPLAY_DECIMALS,
): FormattedAmount {
  let exact: string;
  try {
    exact = canonicalExactDecimal(value);
  } catch {
    return { text: "-", exact: "", truncated: false };
  }

  const negative = exact.startsWith("-");
  const sign = negative ? "-" : "";
  const [whole, fraction = ""] = (negative ? exact.slice(1) : exact).split(".");

  // No trailing zeros after canonicalisation, so a longer fraction really is cut.
  const truncated = fraction.length > displayDecimals;
  const shown = fraction.slice(0, displayDecimals).replace(/0+$/, "");

  if (whole === "0" && shown === "" && exact !== "0") {
    return { text: `${sign}<${smallestShown(displayDecimals)}`, exact, truncated: true };
  }

  const grouped = whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  return {
    text: `${sign}${grouped}${shown ? `.${shown}` : ""}`,
    exact,
    truncated,
  };
}

export function isNonZeroExactDecimal(value: unknown): boolean {
  try {
    return canonicalExactDecimal(value) !== "0";
  } catch {
    return false;
  }
}

// Visual weighting only: never use this Number for labels, totals, validation or payloads.
export function approximateDecimalWeight(value: unknown): number {
  try {
    const approximate = Number(absExactDecimal(value));
    return Number.isFinite(approximate) ? approximate : Number.MAX_VALUE;
  } catch {
    return 0;
  }
}
