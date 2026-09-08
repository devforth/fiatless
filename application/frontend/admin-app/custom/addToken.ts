/**
 * The pure half of AddToken.vue and AssetsPanel.vue: what the dialog sends to
 * the token doors in api/assets.ts, how it reads the answers, and what the
 * network page shows for an admitted asset. Kept out of the components so
 * `tsx --test` can exercise it; the components wire inputs to these and
 * render the result.
 */

/** One row of GET /admin/api/networks. */
export type NetworkRow = { id: string; name: string; network?: string | null; chain_code?: string | null };

/** One row of GET /admin/api/coins (the backend's GetCoinResponse). */
export type CoinRow = { id: string; code: string; name: string; symbol: string };

/** GET /admin/api/blockchains/:id/tokens/describe: what the chain says about a contract. */
export type TokenDescription = {
  blockchain_id: string;
  standard: string;
  contract: string;
  name: string;
  symbol: string;
  decimals: number;
  chain_asset_id: string | null;
  already_admitted: boolean;
  state: string | null;
};

/** One row of GET /admin/api/blockchains/:id/assets (the backend's assetResponse). */
export type NetworkAsset = {
  id: string;
  coin_id: string;
  network_id: string;
  asset_key: string;
  standard: string;
  decimals: number | null;
  onchain_identity: unknown;
  name: string;
  symbol: string;
  logo_url: string;
  state: string;
  reason_code: string | null;
  capabilities: { deposit: boolean; withdraw: boolean; sweep: boolean };
  allowlist_revision: number;
  verified_position: number | null;
  created_at: string;
};

export type AdmitRequest = { contract: string; coin: string; decimals: number; reason: string };
export type CoinRequest = { code: string; name: string; symbol: string; is_active: true; rate_sources: Record<string, never> };
export type EnableRequest = { deposit: boolean; withdraw: boolean; sweep: boolean; verified_by: string; reason: string };

type Built<T> = { ok: true; body: T } | { ok: false; error: string };

export const REASON_MAX_LENGTH = 200;

/** The backend's coin-code rule (routes/coins), in its own words when refused. */
const COIN_CODE = /^[a-z0-9][a-z0-9_-]{0,63}$/;
const COIN_CODE_RULE = "code must be 1-64 lowercase letters, digits, '-' or '_'";

/**
 * A coin whose symbol is the chain's, case-insensitively. A suggestion and
 * nothing more: anyone can deploy a token called USDT, so the operator picks
 * the coin by hand after reading the warning that names this one.
 */
export function suggestCoin(coins: CoinRow[], symbol: string): CoinRow | null {
  const wanted = symbol.trim().toLowerCase();
  if (wanted === "") return null;
  return coins.find((coin) => coin.symbol.trim().toLowerCase() === wanted) ?? null;
}

/** coins.code from the chain's symbol: lowercase, only [a-z0-9_-], starting with a letter or digit. */
export function deriveCoinCode(symbol: string): string {
  return symbol
    .toLowerCase()
    .replace(/[^a-z0-9_-]/g, "")
    .replace(/^[_-]+/, "")
    .slice(0, 64);
}

/**
 * The dialog's state after a lookup: the suggestion, if any, an EMPTY coin
 * selection either way, and the new-coin fields prefilled from the chain.
 */
export function prefillFor(coins: CoinRow[], described: TokenDescription) {
  const suggestion = suggestCoin(coins, described.symbol);
  return {
    mode: suggestion ? ("existing" as const) : ("new" as const),
    suggestion,
    coin: "",
    newCoin: { code: deriveCoinCode(described.symbol), name: described.name, symbol: described.symbol },
  };
}

/** The operator's stated reason, or why it is not one. */
export function reasonError(reason: string): string | null {
  const stated = reason.trim();
  if (stated === "") return "A reason is required.";
  if (stated.length > REASON_MAX_LENGTH) return `A reason is at most ${REASON_MAX_LENGTH} characters.`;
  return null;
}

/** The body of POST /admin/api/blockchains/:id/assets, or the first reason it cannot be sent. */
export function buildAdmitRequest(input: { contract: string; coin: string; decimals: unknown; reason: string }): Built<AdmitRequest> {
  const contract = input.contract.trim();
  const coin = input.coin.trim();
  if (contract === "") return { ok: false, error: "Look the contract up first." };
  if (coin === "") return { ok: false, error: "Choose the ledger coin this contract is credited as." };
  if (typeof input.decimals !== "number" || !Number.isInteger(input.decimals) || input.decimals < 0) {
    return { ok: false, error: "The chain reported no usable decimals for this contract." };
  }
  const why = reasonError(input.reason);
  if (why) return { ok: false, error: why };
  return { ok: true, body: { contract, coin, decimals: input.decimals, reason: input.reason.trim() } };
}

/** The body of POST /admin/api/coins for a coin that does not exist yet. */
export function buildCoinRequest(input: { code: string; name: string; symbol: string }): Built<CoinRequest> {
  const code = input.code.trim().toLowerCase();
  const name = input.name.trim();
  const symbol = input.symbol.trim();
  if (!COIN_CODE.test(code)) return { ok: false, error: COIN_CODE_RULE };
  if (name === "") return { ok: false, error: "The new coin needs a name." };
  if (symbol === "") return { ok: false, error: "The new coin needs a symbol." };
  return { ok: true, body: { code, name, symbol, is_active: true, rate_sources: {} } };
}

/** The body of POST …/assets/:id/enable: at least one capability, and the operator's own words twice. */
export function buildEnableRequest(input: EnableRequest): Built<EnableRequest> {
  if (!input.deposit && !input.withdraw && !input.sweep) {
    return { ok: false, error: "Enable at least one of deposit, withdraw or sweep." };
  }
  const verifiedBy = input.verified_by.trim();
  if (verifiedBy === "") return { ok: false, error: "Say how you verified the contract." };
  const why = reasonError(input.reason);
  if (why) return { ok: false, error: why };
  return {
    ok: true,
    body: { deposit: input.deposit, withdraw: input.withdraw, sweep: input.sweep, verified_by: verifiedBy, reason: input.reason.trim() },
  };
}

/**
 * What the operator reads when the backend says no. A 409 carries a stable
 * reason code and a sentence; both are shown, the reason first so the same
 * refusal always starts with the same words. Any other refusal is the
 * backend's `error` verbatim, and an answer with no words is its status.
 */
export function describeErrorText(status: number, body: unknown): string {
  const record = (body ?? {}) as { reason?: unknown; message?: unknown; error?: unknown };
  if (status === 409 && (typeof record.reason === "string" || typeof record.message === "string")) {
    const reason = typeof record.reason === "string" && record.reason !== "" ? record.reason : "refused";
    const message =
      typeof record.message === "string" && record.message !== "" ? record.message : "The backend refused the request.";
    return `${reason}: ${message}`;
  }
  if (typeof record.error === "string" && record.error !== "") return record.error;
  return `HTTP ${status}`;
}

/**
 * The sentence after Confirm. The backend writes it in the operator's terms —
 * the token and the network, never an allowlist revision number — and the
 * dialog shows it verbatim; the fallbacks below only cover an answer with no
 * sentence. 202 is an admission: `adopted` means the scanner already decodes
 * the token, `pending_restart` that this backend did not follow and needs a
 * restart. 200 is an asset that was already there.
 */
export function describeAdmitResult(status: number, body: unknown): { ok: boolean; message: string } {
  const record = (body ?? {}) as { already_admitted?: unknown; status?: unknown; message?: unknown };
  const said = typeof record.message === "string" && record.message.trim() !== "" ? record.message : null;
  if (status === 202) {
    if (record.status === "pending_restart") {
      return {
        ok: true,
        message:
          said ??
          "The token is admitted, but this backend has not picked it up. Restart the backend, then enable the token on the network's page.",
      };
    }
    return {
      ok: true,
      message:
        said ??
        "The token is admitted and the scanner already decodes it. It stays inert until you enable it on the network's page.",
    };
  }
  if (status === 200 && record.already_admitted === true) {
    return {
      ok: true,
      message: said ?? "This contract is already admitted on this network; nothing was changed. Enable it on the network's page.",
    };
  }
  return { ok: false, message: describeErrorText(status, body) };
}

/** The contract, mint or issuer an asset's onchain_identity names, for the table. */
export function identityOf(identity: unknown): string {
  let value = identity;
  if (typeof identity === "string") {
    try {
      value = JSON.parse(identity);
    } catch {
      return identity;
    }
  }
  const record = (value ?? {}) as Record<string, unknown>;
  const text = (field: string) => (typeof record[field] === "string" && record[field] !== "" ? String(record[field]) : "");
  if (text("contract_address")) return text("contract_address");
  if (text("mint")) return text("mint");
  if (text("issuer")) return text("currency") ? `${text("currency")}:${text("issuer")}` : text("issuer");
  if (text("kind") === "native") return "native";
  return "-";
}

/** Only a pending asset can be enabled; the backend answers 409 to anything else. */
export function canEnable(state: string): boolean {
  return state === "pending_validation" || state === "pending_backfill";
}
