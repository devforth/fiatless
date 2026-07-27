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
