// Pure logic of AddEVMChain.vue, kept out of the component so tsx --test can reach it.
import { errorMessageOf } from "./withdrawalForm.js";
import { feeLimitsPayload, type FeeLimitsInput, type FeeLimitsPayload } from "./feeLimits.js";

export type RegistryChain = {
  name: string;
  chain: string;
  chain_id: number;
  native_currency?: { name?: string; symbol?: string; decimals?: number } | null;
  /** Informational only: the registry's SLIP-44 (0 = none, 1 = testnet) is not what EVM wallets derive with. */
  slip44?: number | null;
  explorers?: string[] | null;
};

export type EVMChainSelection = {
  signer_profile: string;
  node_profile: string;
  indexer_profile: string;
  slip44: number;
  // Its fee policy's first revision: no default fits every chain's wei.
  fees: FeeLimitsInput;
};

export type CreateEVMChainPayload = {
  name: string;
  symbol: string;
  chain_id: number;
  explorer_url: string;
  native_name: string;
  native_symbol: string;
  native_decimals: 18;
  slip44: number;
  signer_profile: string;
  node_profile: string;
  indexer_profile: string;
} & FeeLimitsPayload;

// 60 like every EVM wallet: the treasury derived at this coin type is bound immutably on the first restart.
export const DEFAULT_EVM_SLIP44 = 60;

/** Hardened-range bound the backend enforces: slip44 must be below 2^31. */
const MAX_SLIP44 = 2 ** 31;

/** Native decimals dynamic EVM v1 supports; the registry's value must agree or be absent. */
export const REQUIRED_NATIVE_DECIMALS = 18;

export function nativeDecimalsOf(chain: RegistryChain | null | undefined): number | null {
  const decimals = chain?.native_currency?.decimals;
  return typeof decimals === "number" ? decimals : null;
}

export function explorerUrlOf(chain: RegistryChain): string {
  return (chain.explorers ?? []).find((url) => typeof url === "string" && url.startsWith("https://")) ?? "";
}

export function buildCreateEVMChainPayload(
  chain: RegistryChain | null | undefined,
  selection: EVMChainSelection,
): { payload: CreateEVMChainPayload } | { error: string } {
  if (!chain) return { error: "Select a chain from the registry." };
  const decimals = nativeDecimalsOf(chain);
  if (decimals !== null && decimals !== REQUIRED_NATIVE_DECIMALS) {
    return { error: `Native asset must have ${REQUIRED_NATIVE_DECIMALS} decimals (registry: ${decimals}).` };
  }
  const profiles = {
    signer_profile: selection.signer_profile.trim(),
    node_profile: selection.node_profile.trim(),
    indexer_profile: selection.indexer_profile.trim(),
  };
  for (const [field, value] of Object.entries(profiles)) {
    if (value === "") return { error: `${field.charAt(0).toUpperCase()}${field.slice(1).replace("_", " ")} ID is required.` };
  }
  if (!Number.isInteger(selection.slip44) || selection.slip44 < 0 || selection.slip44 >= MAX_SLIP44) {
    return { error: "Coin type must be a whole number from 0 to 2147483647." };
  }
  const native = chain.native_currency ?? {};
  const nativeSymbol = native.symbol || chain.chain;
  const fees = feeLimitsPayload(selection.fees, nativeSymbol);
  if ("error" in fees) return fees;
  return {
    payload: {
      name: chain.name,
      // Built-in chains spell chains.symbol as the native symbol (ETH, BNB, TRX).
      symbol: nativeSymbol,
      chain_id: chain.chain_id,
      explorer_url: explorerUrlOf(chain),
      native_name: native.name || chain.name,
      native_symbol: nativeSymbol,
      native_decimals: REQUIRED_NATIVE_DECIMALS,
      slip44: selection.slip44,
      ...profiles,
      ...fees.payload,
    },
  };
}

// 202 is the only success, and it only stages the chain: the backend must be restarted.
export function describeStagingResult(
  status: number,
  body: unknown,
  chainName: string,
): { ok: boolean; message: string } {
  const record = (body ?? {}) as { id?: unknown; status?: unknown };
  if (status === 202 && record.status === "pending_restart") {
    return { ok: true, message: `${chainName} staged. Restart the backend to start it.` };
  }
  return { ok: false, message: `${chainName} was not staged: ${errorMessageOf(body, status)}` };
}
