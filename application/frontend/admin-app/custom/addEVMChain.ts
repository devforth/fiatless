/**
 * The pure half of AddEVMChain.vue: what the dialog sends to
 * POST /admin/api/blockchains and how it reads the answer. Kept out of the
 * component so `tsx --test` can exercise it; the component only wires inputs
 * to these and renders the result.
 */

/** One entry of GET /admin/api/blockchains/evm/available (chainid.network). */
export type RegistryChain = {
  name: string;
  chain: string;
  chain_id: number;
  native_currency?: { name?: string; symbol?: string; decimals?: number } | null;
  /**
   * The registry's SLIP-44 entry, serialised by the backend as a plain
   * number: `0` when the registry has none (Base, Arbitrum, OP), `966` for
   * Polygon, `1` for every testnet. None of those is what an EVM wallet
   * derives with, so it is shown for information and never used as the
   * default — see DEFAULT_EVM_SLIP44.
   */
  slip44?: number | null;
  explorers?: string[] | null;
};

/** What the operator types: three catalog profile IDs and the coin type. */
export type EVMChainSelection = {
  signer_profile: string;
  node_profile: string;
  indexer_profile: string;
  slip44: number;
};

/** The body POST /api/v1/blockchains decodes (CreateEVMChainRequestBody). */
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
};

/**
 * Coin type 60 on every EVM chain, which is what the built-in Ethereum and
 * BSC networks, `.env.example` and every EVM wallet use. The backend binds the
 * treasury address derived at this coin type immutably on the first restart,
 * so the dialog defaults to 60 rather than to the registry's per-chain value
 * (an absent entry arrives as 0, which is Bitcoin's coin type).
 */
export const DEFAULT_EVM_SLIP44 = 60;

/** Hardened-range bound the backend enforces: slip44 must be below 2^31. */
const MAX_SLIP44 = 2 ** 31;

/** Native decimals dynamic EVM v1 supports; the registry's value must agree or be absent. */
export const REQUIRED_NATIVE_DECIMALS = 18;

/** The registry's native decimals, or null when the entry declares none. */
export function nativeDecimalsOf(chain: RegistryChain | null | undefined): number | null {
  const decimals = chain?.native_currency?.decimals;
  return typeof decimals === "number" ? decimals : null;
}

/** The first explorer the backend accepts (absolute HTTPS), else none. */
export function explorerUrlOf(chain: RegistryChain): string {
  return (chain.explorers ?? []).find((url) => typeof url === "string" && url.startsWith("https://")) ?? "";
}

/**
 * Builds the request body, or names the first reason it cannot be built.
 * Everything the backend validates is validated there too; this only refuses
 * what the dialog can see is wrong before a round trip, in the same words.
 */
export function buildCreateEVMChainPayload(
  chain: RegistryChain | null | undefined,
  selection: EVMChainSelection,
): { payload: CreateEVMChainPayload } | { error: string } {
  if (!chain) return { error: "Select a chain from the registry." };
  const decimals = nativeDecimalsOf(chain);
  if (decimals !== null && decimals !== REQUIRED_NATIVE_DECIMALS) {
    return { error: `Dynamic EVM v1 supports native assets with exactly 18 decimals; the registry lists ${decimals}.` };
  }
  const profiles = {
    signer_profile: selection.signer_profile.trim(),
    node_profile: selection.node_profile.trim(),
    indexer_profile: selection.indexer_profile.trim(),
  };
  for (const [field, value] of Object.entries(profiles)) {
    if (value === "") return { error: `${field.replace("_", " ")} is required.` };
  }
  if (!Number.isInteger(selection.slip44) || selection.slip44 < 0 || selection.slip44 >= MAX_SLIP44) {
    return { error: "slip44 must be an integer between 0 and 2147483647." };
  }
  const native = chain.native_currency ?? {};
  const nativeSymbol = native.symbol || chain.chain;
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
    },
  };
}

/**
 * The sentence the operator reads after Save. 202 is the only success and it
 * is a staged row, not a live chain: nothing hot-loads, the backend has to be
 * restarted. Anything else quotes the backend's own reason, which names the
 * profile or field to fix.
 */
export function describeStagingResult(
  status: number,
  body: unknown,
  chainName: string,
): { ok: boolean; message: string } {
  const record = (body ?? {}) as { id?: unknown; status?: unknown; error?: unknown };
  if (status === 202 && record.status === "pending_restart") {
    return {
      ok: true,
      message:
        `${chainName} is staged as blockchain ${String(record.id ?? "?")} (pending_restart). ` +
        "Nothing is ingested yet: restart the Fiatless backend, which admits the chain on startup, " +
        "then check Chain Sync for a checkpoint on this blockchain id.",
    };
  }
  const reason = typeof record.error === "string" && record.error !== "" ? record.error : `HTTP ${status}`;
  return { ok: false, message: `${chainName} was not staged: ${reason}` };
}
