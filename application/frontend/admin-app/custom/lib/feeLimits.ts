// Pure logic of FeeLimits.vue and Add EVM chain's fee fields: gwei and the native coin to wei and back, exactly.
import { canonicalExactDecimal } from "../shared/exactDecimal.js";

export const FEE_POLICY_DOOR = "custom:fee_policy.configure";

const GWEI_PLACES = 9;
// Every EVM network the console adds has 18 native decimals, as Ethereum's and BSC's coins do.
const NATIVE_PLACES = 18;
const UINT256 = 2n ** 256n;

/** GET /admin/api/networks/:id/fee-policy: the newest revision, in wei as text. */
export type FeePolicy = {
  revision: string;
  maximum_gas_limit: string;
  maximum_fee_per_gas_atomic: string;
  maximum_total_fee_atomic: string;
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
  if (!policy) return "Not set";
  return (
    `${Number(policy.maximum_gas_limit).toLocaleString("en-US")} gas · ` +
    `${fromWei(policy.maximum_fee_per_gas_atomic, GWEI_PLACES)} gwei · ` +
    `${fromWei(policy.maximum_total_fee_atomic, NATIVE_PLACES)} ${symbol}`
  );
}

export function feeLimitsInput(policy: FeePolicy | null): FeeLimitsInput {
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
