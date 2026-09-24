// Home's money rows. Amounts stay exact-decimal strings; an unread figure is null, never "0".

import { formatAssetAmount, isPositiveExactDecimal, multiplyExactDecimals, USD_DECIMALS } from "./exactDecimal.js";
import { referenceState, type Rate } from "./rates.js";
import { readyToPayOut, treasuryFloor, type TreasuryReserve } from "./withdrawalForm.js";
import type { TreasuryFunding } from "./chainStatus.js";

export type TreasuryRow = {
  blockchain_id: string;
  chain_name: string;
  network?: string | null;
  chain_code?: string | null;
  wallet_id: string | null;
  treasury_history_sync_status: string | null;
  chain_asset_id: string | null;
  coin_code: string | null;
  symbol: string | null;
  standard?: string | null;
  confirmed_amount: string | null;
};
export type LedgerBalance = { asset_id: string; confirmed: string; held: string; available: string };
/** Per network; null when that network's ledger could not be read. */
export type Ledgers = Record<string, LedgerBalance[] | null>;
export type ArrivingRow = { blockchain_id: string; chain_asset_id: string; symbol: string | null; amount: string };
/** The runtime asset catalog: names assets the treasury has never held. */
export type AssetInfo = { id: string; symbol?: string; coin_id?: string };
export type Checkpoint = {
  last_successful_scan_at: string | null;
  scanner_lag: string | null;
  scanner_stale: boolean | null;
  halted_at: string | null;
};

export type HomeRow = {
  key: string;
  symbol: string;
  network: string;
  balance: string | null;
  usd: string | null;
  ready: string | null;
  arriving: string | null;
  /** Top-ups sent straight to the treasury are not in this balance. */
  uncounted: boolean;
};

// Confirmed at the treasury, or null while its address or history is unresolved: a partial history is not a balance.
function treasuryConfirmed(network: TreasuryRow | undefined, row: TreasuryRow | undefined): string | null {
  if (!network?.wallet_id || network.treasury_history_sync_status !== "completed") return null;
  return row?.confirmed_amount ?? "0";
}

function usdValue(amount: string | null, rate: Rate | undefined, now: number): string | null {
  if (amount === null || !rate?.price || !isPositiveExactDecimal(rate.price) || !referenceState(rate, now).eligible) return null;
  return formatAssetAmount(multiplyExactDecimals(amount, rate.price), USD_DECIMALS).text;
}

export function homeBalanceRows(
  treasuries: TreasuryRow[],
  ledgers: Ledgers,
  arriving: ArrivingRow[] | null,
  rates: Rate[],
  now: number,
  assets: AssetInfo[] = [],
  reserves: TreasuryReserve[] | null = null,
  funding: TreasuryFunding[] | null = null,
): HomeRow[] {
  const networks = new Map<string, TreasuryRow>();
  const held = new Map<string, TreasuryRow>();
  for (const row of treasuries) {
    if (!networks.has(row.blockchain_id)) networks.set(row.blockchain_id, row);
    if (row.chain_asset_id) held.set(row.chain_asset_id, row);
  }
  const incoming = new Map((arriving ?? []).map((row) => [row.chain_asset_id, row]));
  const catalog = new Map(assets.map((asset) => [asset.id, asset]));
  const uncounted = new Set((funding ?? []).map((row) => row.chain_asset_id));

  const keys = new Map<string, string>();
  for (const row of treasuries) if (row.chain_asset_id) keys.set(row.chain_asset_id, row.blockchain_id);
  for (const [network, balances] of Object.entries(ledgers)) for (const balance of balances ?? []) keys.set(balance.asset_id, network);
  for (const row of arriving ?? []) keys.set(row.chain_asset_id, row.blockchain_id);

  return [...keys].map(([assetId, networkId]) => {
    const network = networks.get(networkId);
    const treasury = held.get(assetId);
    const info = catalog.get(assetId);
    const balances = ledgers[networkId];
    const ledger = balances === null || balances === undefined ? null : balances.find((row) => row.asset_id === assetId) ?? { confirmed: "0", held: "0", available: "0" };
    const onChain = treasuryConfirmed(network, treasury);
    // Nothing at the treasury leaves nothing to pay out, whatever it must keep.
    const floor = treasury ? treasuryFloor(treasury, reserves) : "0";
    const rate = rates.find((entry) => (treasury?.coin_code && entry.coin_code === treasury.coin_code) || (info?.coin_id && entry.coin_id === info.coin_id));
    const balance = ledger?.confirmed ?? null;
    return {
      key: assetId,
      symbol: treasury?.symbol || info?.symbol || incoming.get(assetId)?.symbol || "—",
      network: [network?.chain_name, network?.network].filter(Boolean).join(" "),
      balance,
      usd: usdValue(balance, rate, now),
      ready: ledger ? readyToPayOut(ledger.available, ledger.held, onChain, floor) : null,
      arriving: arriving === null ? null : incoming.get(assetId)?.amount ?? "0",
      uncounted: uncounted.has(assetId),
    };
  }).sort((a, b) => a.network.localeCompare(b.network)); // stable: keeps the treasury's native-first order
}

// At the head means scanner_lag = 0, the same test the backend applies before it reserves a payout.
export function networksDelayed(checkpoints: Checkpoint[]): number {
  return checkpoints.filter((point) =>
    Boolean(point.halted_at) || point.scanner_stale !== false || point.scanner_lag !== "0" || !point.last_successful_scan_at,
  ).length;
}

export function waited(since: string | null, now: number): string {
  const minutes = since === null ? NaN : Math.floor((now - Date.parse(since)) / 60000);
  if (!Number.isFinite(minutes)) return "";
  if (minutes < 60) return `${Math.max(minutes, 0)} min`;
  if (minutes < 1440) return `${Math.floor(minutes / 60)} h`;
  return `${Math.floor(minutes / 1440)} d`;
}
