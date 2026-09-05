// Exact decimal helpers shared by server-side AdminForth endpoints and browser
// components. Values never pass through JavaScript Number for validation,
// totals, labels, or API payloads.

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

/**
 * How many fractional digits a balance headline shows. An 18-decimal token
 * printed in full is unreadable, so the headline stops at 8 and the caller
 * keeps `exact` for the tooltip.
 */
const DISPLAY_DECIMALS = 8;

/** The smallest magnitude the headline can spell at DISPLAY_DECIMALS. */
const SMALLEST_SHOWN = `0.${"0".repeat(DISPLAY_DECIMALS - 1)}1`;

export type FormattedAmount = {
  /** What to print: grouped, trailing zeros gone, at most 8 decimals. */
  text: string;
  /** The full value, unrounded and ungrouped — belongs in a title/tooltip. */
  exact: string;
  /** True when `text` is missing digits `exact` has. */
  truncated: boolean;
};

/**
 * Balance formatting for a wallet screen. Digits are never rounded UP: a
 * balance that reads higher than it is would be a lie on a money screen, so
 * the tail is cut and the cut is declared. A value too small to spell at 8
 * decimals shows as "<0.00000001" rather than as "0" — a non-zero balance
 * must never render as nothing.
 */
export function formatAssetAmount(value: unknown): FormattedAmount {
  let exact: string;
  try {
    exact = canonicalExactDecimal(value);
  } catch {
    return { text: "-", exact: "", truncated: false };
  }

  const negative = exact.startsWith("-");
  const sign = negative ? "-" : "";
  const [whole, fraction = ""] = (negative ? exact.slice(1) : exact).split(".");

  // canonicalExactDecimal already dropped trailing zeros, so a fraction longer
  // than the display width ends in a significant digit: it really is cut.
  const truncated = fraction.length > DISPLAY_DECIMALS;
  const shown = fraction.slice(0, DISPLAY_DECIMALS).replace(/0+$/, "");

  if (whole === "0" && shown === "" && exact !== "0") {
    return { text: `${sign}<${SMALLEST_SHOWN}`, exact, truncated: true };
  }

  const grouped = whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  return {
    text: `${sign}${grouped}${shown ? `.${shown}` : ""}`,
    exact,
    truncated,
  };
}

/** Whether a persisted amount is worth showing at all (0 and "0.000" are not). */
export function isNonZeroExactDecimal(value: unknown): boolean {
  try {
    return canonicalExactDecimal(value) !== "0";
  } catch {
    return false;
  }
}

// This is intentionally for non-monetary visual weighting only. Exact labels,
// totals, validation, and payloads must use the helpers above.
export function approximateDecimalWeight(value: unknown): number {
  try {
    const approximate = Number(absExactDecimal(value));
    return Number.isFinite(approximate) ? approximate : Number.MAX_VALUE;
  } catch {
    return 0;
  }
}
