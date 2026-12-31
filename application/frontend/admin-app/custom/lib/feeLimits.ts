// Pure logic of FeeLimits.vue: gwei and the native coin to wei and back, exactly.
import { canonicalExactDecimal } from "../shared/exactDecimal.js";

export const FEE_POLICY_DOOR = "custom:fee_policy.configure";

const GWEI_PLACES = 9;
// Every EVM network here has a native coin of 18 decimals, as Ethereum's and BSC's are.
const NATIVE_PLACES = 18;
const UINT256 = 2n ** 256n;

/** GET /admin/api/networks/:id/fee-policy: the newest revision, in wei as text, and its estimation in basis points. */
export type FeePolicy = {
  revision: string;
  maximum_gas_limit: string;
  maximum_fee_per_gas_atomic: string;
  maximum_total_fee_atomic: string;
  gas_headroom_bps: number;
  base_fee_headroom_bps: number;
  slow_fee_multiplier_bps: number;
  normal_fee_multiplier_bps: number;
  fast_fee_multiplier_bps: number;
  created_at: string;
};

export type FeeLimitsInput = { gas: string; gwei: string; total: string };

export type FeeLimitsPayload = {
  maximum_gas_limit: number;
  maximum_fee_per_gas_atomic: string;
  maximum_total_fee_atomic: string;
};

// "1.5" at 9 places is "1500000000"; null for anything but a positive amount with at most that many places.
export function toWei(text: string, places: number): string | null {
  const match = /^(\d+)(?:\.(\d+))?$/.exec(text.trim());
  if (!match || (match[2] ?? "").length > places) return null;
  const wei = BigInt(match[1] + (match[2] ?? "").padEnd(places, "0"));
  return wei > 0n && wei < UINT256 ? wei.toString() : null;
}

export function fromWei(wei: string, places: number): string {
  const digits = wei.padStart(places + 1, "0");
  return canonicalExactDecimal(`${digits.slice(0, -places)}.${digits.slice(-places)}`);
}

export function feeLimitsText(policy: FeePolicy | null, symbol: string): string {
  if (!policy) return "Not set: this network only receives";
  return (
    `${Number(policy.maximum_gas_limit).toLocaleString("en-US")} gas · ` +
    `${fromWei(policy.maximum_fee_per_gas_atomic, GWEI_PLACES)} gwei · ` +
    `${fromWei(policy.maximum_total_fee_atomic, NATIVE_PLACES)} ${symbol}`
  );
}

export function feeLimitsInput(policy: FeePolicy | null): FeeLimitsInput {
  // An added network: a built-in one takes the backend's own limits at its first start.
  if (!policy) return { gas: "200000", gwei: "", total: "" };
  return {
    gas: policy.maximum_gas_limit,
    gwei: fromWei(policy.maximum_fee_per_gas_atomic, GWEI_PLACES),
    total: fromWei(policy.maximum_total_fee_atomic, NATIVE_PLACES),
  };
}

export function feeLimitsPayload(
  input: FeeLimitsInput,
  symbol: string,
): { payload: FeeLimitsPayload } | { error: string } {
  const gas = input.gas.trim();
  if (!/^[1-9]\d*$/.test(gas) || !Number.isSafeInteger(Number(gas))) {
    return { error: "Max gas must be a whole number above 0." };
  }
  const perGas = toWei(input.gwei, GWEI_PLACES);
  if (!perGas) return { error: "Max gas price must be an amount of gwei above 0, with at most 9 decimals." };
  const total = toWei(input.total, NATIVE_PLACES);
  if (!total) return { error: `Max fee must be an amount of ${symbol} above 0, with at most 18 decimals.` };
  return {
    payload: { maximum_gas_limit: Number(gas), maximum_fee_per_gas_atomic: perGas, maximum_total_fee_atomic: total },
  };
}

/** The estimation's five settings as the form shows them: each a percent of what it scales. */
export type EstimationInput = { gas: string; base: string; slow: string; normal: string; fast: string };

const ESTIMATION = {
  gas: "gas_headroom_bps",
  base: "base_fee_headroom_bps",
  slow: "slow_fee_multiplier_bps",
  normal: "normal_fee_multiplier_bps",
  fast: "fast_fee_multiplier_bps",
} as const;

export type EstimationPayload = Partial<Record<(typeof ESTIMATION)[keyof typeof ESTIMATION], number>>;

// A basis point is a hundredth of a percent; null for anything but a percent with at most two decimals.
export function toBasisPoints(text: string): number | null {
  const match = /^(\d{1,4})(?:\.(\d{1,2}))?$/.exec(text.trim());
  return match ? Number(match[1]) * 100 + Number((match[2] ?? "").padEnd(2, "0")) : null;
}

/** The newest revision's; blank with none, so the backend keeps its defaults. */
export function estimationInput(policy: FeePolicy | null): EstimationInput {
  const percent = (bps: number | undefined) => (bps === undefined ? "" : fromWei(String(bps), 2));
  return {
    gas: percent(policy?.gas_headroom_bps),
    base: percent(policy?.base_fee_headroom_bps),
    slow: percent(policy?.slow_fee_multiplier_bps),
    normal: percent(policy?.normal_fee_multiplier_bps),
    fast: percent(policy?.fast_fee_multiplier_bps),
  };
}

/** What the backend's policy check refuses, named first; a blank field keeps the newest revision's. */
export function estimationPayload(input: EstimationInput): { payload: EstimationPayload } | { error: string } {
  const payload: EstimationPayload = {};
  for (const [field, key] of Object.entries(ESTIMATION) as [keyof EstimationInput, keyof EstimationPayload][]) {
    if (input[field].trim() === "") continue;
    const bps = toBasisPoints(input[field]);
    if (bps === null || bps < 10_000 || bps > 100_000) {
      return { error: "Each estimation percent is 100 to 1000, with at most 2 decimals." };
    }
    payload[key] = bps;
  }
  const { slow_fee_multiplier_bps: slow, normal_fee_multiplier_bps: normal, fast_fee_multiplier_bps: fast } = payload;
  if (slow !== undefined && normal !== undefined && fast !== undefined && (slow > normal || normal > fast)) {
    return { error: "Priority fees: slow at most normal, normal at most fast." };
  }
  return { payload };
}
