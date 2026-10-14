// Pure logic of AddToken.vue and AssetsPanel.vue, kept out of the components so tsx --test can reach it.
import { resolveDeploymentMode } from "./deploymentMode.js";

// Mainnet's backend mounts none of the listing routes (server/router.go).
export const MAINNET_LISTING = "On mainnet, networks and assets come from the server: list a token there with " +
  "fiatless admit-asset, then fiatless enable-asset, as section 5 of the mainnet launch checklist shows.";

/** What replaces the console's listing doors on mainnet; empty elsewhere. */
export function serverListingNote(routeMeta: { mode?: unknown } | null | undefined): string {
  return resolveDeploymentMode(routeMeta) === "mainnet" ? MAINNET_LISTING : "";
}

export type NetworkRow = { id: string; name: string; network?: string | null; chain_code?: string | null };

export type CoinRow = { id: string; code: string; name: string; symbol: string };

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
export type EnableRequest = { deposit: boolean; withdraw: boolean; verified_by: string; reason: string };

type Built<T> = { ok: true; body: T } | { ok: false; error: string };

export const REASON_MAX_LENGTH = 200;

/** The backend's coin-code rule (routes/coins), in its own words when refused. */
const COIN_CODE = /^[a-z0-9][a-z0-9_-]{0,63}$/;
const COIN_CODE_RULE = "code must be 1-64 lowercase letters, digits, '-' or '_'";

// Only a suggestion: anyone can deploy a token called USDT, so the operator still picks the coin.
export function suggestCoin(coins: CoinRow[], symbol: string): CoinRow | null {
  const wanted = symbol.trim().toLowerCase();
  if (wanted === "") return null;
  return coins.find((coin) => coin.symbol.trim().toLowerCase() === wanted) ?? null;
}

export function deriveCoinCode(symbol: string): string {
  return symbol
    .toLowerCase()
    .replace(/[^a-z0-9_-]/g, "")
    .replace(/^[_-]+/, "")
    .slice(0, 64);
}

// The coin selection starts empty even with a suggestion: the operator must choose it.
export function prefillFor(coins: CoinRow[], described: TokenDescription) {
  const suggestion = suggestCoin(coins, described.symbol);
  return {
    mode: suggestion ? ("existing" as const) : ("new" as const),
    suggestion,
    coin: "",
    newCoin: { code: deriveCoinCode(described.symbol), name: described.name, symbol: described.symbol },
  };
}

export function reasonError(reason: string): string | null {
  const stated = reason.trim();
  if (stated === "") return "A reason is required.";
  if (stated.length > REASON_MAX_LENGTH) return `A reason is at most ${REASON_MAX_LENGTH} characters.`;
  return null;
}

export function buildAdmitRequest(input: { contract: string; coin: string; decimals: unknown; reason: string }): Built<AdmitRequest> {
  const contract = input.contract.trim();
  const coin = input.coin.trim();
  if (contract === "") return { ok: false, error: "Look the contract up first." };
  if (coin === "") return { ok: false, error: "Choose an asset." };
  if (typeof input.decimals !== "number" || !Number.isInteger(input.decimals) || input.decimals < 0) {
    return { ok: false, error: "The contract reports no usable decimals." };
  }
  const why = reasonError(input.reason);
  if (why) return { ok: false, error: why };
  return { ok: true, body: { contract, coin, decimals: input.decimals, reason: input.reason.trim() } };
}

export function buildCoinRequest(input: { code: string; name: string; symbol: string }): Built<CoinRequest> {
  const code = input.code.trim().toLowerCase();
  const name = input.name.trim();
  const symbol = input.symbol.trim();
  if (!COIN_CODE.test(code)) return { ok: false, error: COIN_CODE_RULE };
  if (name === "") return { ok: false, error: "Name the new asset." };
  if (symbol === "") return { ok: false, error: "Give the new asset a symbol." };
  return { ok: true, body: { code, name, symbol, is_active: true, rate_sources: {} } };
}

export function buildEnableRequest(input: EnableRequest): Built<EnableRequest> {
  if (!input.deposit && !input.withdraw) {
    return { ok: false, error: "Enable at least one of deposit or withdraw." };
  }
  const verifiedBy = input.verified_by.trim();
  if (verifiedBy === "") return { ok: false, error: "Say how you verified the contract." };
  const why = reasonError(input.reason);
  if (why) return { ok: false, error: why };
  return {
    ok: true,
    body: { deposit: input.deposit, withdraw: input.withdraw, verified_by: verifiedBy, reason: input.reason.trim() },
  };
}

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

// 202 is an admission ("adopted": already decoded; "pending_restart": needs a backend restart); 200 was already admitted.
export function describeAdmitResult(status: number, body: unknown): { ok: boolean; message: string } {
  const record = (body ?? {}) as { already_admitted?: unknown; status?: unknown; message?: unknown };
  const said = typeof record.message === "string" && record.message.trim() !== "" ? record.message : null;
  if (status === 202) {
    if (record.status === "pending_restart") {
      return { ok: true, message: said ?? "Admitted. Restart the backend, then enable it on the network page." };
    }
    return { ok: true, message: said ?? "Admitted. Enable it on the network page to use it." };
  }
  if (status === 200 && record.already_admitted === true) {
    return { ok: true, message: said ?? "Already admitted; nothing changed." };
  }
  return { ok: false, message: describeErrorText(status, body) };
}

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

const ASSET_STATES: Record<string, string> = {
  active: "Active",
  pending_validation: "Admitted",
  pending_backfill: "Backfilling",
  quarantined: "Quarantined",
  rejected: "Rejected",
};

// A state this console does not know keeps its own spelling, so it is noticed.
export function assetStateLabel(state: string | null | undefined): string {
  if (!state) return "Unknown";
  return ASSET_STATES[state] ?? state;
}
