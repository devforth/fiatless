// Home's money rows. Amounts stay exact-decimal strings; an unread figure is null, never "0".

import { formatConsoleDateTime } from "./consoleDate.js";
import { formatAssetAmount, isPositiveExactDecimal, multiplyExactDecimals, USD_DECIMALS } from "./exactDecimal.js";
import { referenceState, type Rate } from "./rates.js";
import { gapLine, refusalLine, stakedText, type GapLine, type TreasuryNetwork } from "./treasuryCount.js";

/** A row of /overview/treasury: it names the network and the asset's coin. */
export type TreasuryRow = {
  blockchain_id: string;
  chain_name: string;
  network?: string | null;
  chain_asset_id: string | null;
  coin_code: string | null;
};
export type ArrivingRow = { blockchain_id: string; chain_asset_id: string; symbol: string | null; amount: string };
/** The runtime asset catalog: names assets the treasury has never held. */
export type AssetInfo = { id: string; symbol?: string; coin_id?: string };
export type Checkpoint = {
  last_successful_scan_at: string | null;
  scanner_lag: string | null;
  scanner_stale: boolean | null;
  halted_at: string | null;
  failing: boolean | null;
};

export type HomeRow = {
  key: string;
  symbol: string;
  network: string;
  networkId: string;
  /** On chain at our addresses: the treasury's reading and what the deposit addresses hold at its block. */
  onChain: string | null;
  /** A deposit address's history is still being read, so onChain may be off. */
  partial: boolean;
  usd: string | null;
  staked: ReturnType<typeof stakedText>;
  ready: string | null;
  /** Why ready reads 0 while the asset's transfers are refused, and what lifts it. */
  refusal: string | null;
  arriving: string | null;
  gap: GapLine | null;
};

function usdValue(amount: string | null, rate: Rate | undefined, now: number): string | null {
  if (amount === null || !rate?.price || !isPositiveExactDecimal(rate.price) || !referenceState(rate, now).eligible) return null;
  return formatAssetAmount(multiplyExactDecimals(amount, rate.price), USD_DECIMALS).text;
}

// Ready is the backend's payable: what the payout gates admit now, net of fees and floors.
export function homeBalanceRows(
  networks: TreasuryNetwork[],
  treasuries: TreasuryRow[],
  arriving: ArrivingRow[] | null,
  rates: Rate[],
  now: number,
  assets: AssetInfo[] = [],
): HomeRow[] {
  const labels = new Map<string, string>();
  const coins = new Map<string, string>();
  for (const row of treasuries) {
    if (!labels.has(row.blockchain_id)) labels.set(row.blockchain_id, [row.chain_name, row.network].filter(Boolean).join(" "));
    if (row.chain_asset_id && row.coin_code) coins.set(row.chain_asset_id, row.coin_code);
  }
  const incoming = new Map((arriving ?? []).map((row) => [row.chain_asset_id, row]));
  const catalog = new Map(assets.map((asset) => [asset.id, asset]));
  const rateOf = (assetId: string) => rates.find((entry) =>
    (coins.has(assetId) && entry.coin_code === coins.get(assetId)) || (catalog.get(assetId)?.coin_id && entry.coin_id === catalog.get(assetId)?.coin_id));
  const arrivingOf = (assetId: string) => (arriving === null ? null : incoming.get(assetId)?.amount ?? "0");

  const rows: HomeRow[] = [];
  const seen = new Set<string>();
  for (const network of networks) {
    for (const asset of network.assets) {
      seen.add(asset.asset_id);
      const onChain = asset.custody?.amount ?? null;
      rows.push({
        key: asset.asset_id,
        symbol: asset.symbol || catalog.get(asset.asset_id)?.symbol || "—",
        network: labels.get(network.network_id) || network.name,
        networkId: network.network_id,
        onChain,
        partial: asset.custody !== null && asset.custody.deposits_complete === false,
        usd: usdValue(onChain, rateOf(asset.asset_id), now),
        staked: stakedText(asset),
        ready: asset.payable,
        refusal: refusalLine(asset, formatConsoleDateTime),
        arriving: arrivingOf(asset.asset_id),
        gap: gapLine(asset),
      });
    }
  }
  // Money arriving for an asset the treasury read does not list still shows.
  for (const row of arriving ?? []) {
    if (seen.has(row.chain_asset_id)) continue;
    seen.add(row.chain_asset_id);
    rows.push({
      key: row.chain_asset_id,
      symbol: row.symbol || catalog.get(row.chain_asset_id)?.symbol || "—",
      network: labels.get(row.blockchain_id) ?? "",
      networkId: row.blockchain_id,
      onChain: null,
      partial: false,
      usd: null,
      staked: null,
      ready: null,
      refusal: null,
      arriving: row.amount,
      gap: null,
    });
  }
  return rows.sort((a, b) => a.network.localeCompare(b.network)); // stable: keeps native first within a network
}

// Halted, stale, failing, never scanned, or behind its node at all. The scanner's state, not the payout answer: the
// guard admits a lag under the confirmation count, and Ready carries its answer.
export function networksDelayed(checkpoints: Checkpoint[]): number {
  return checkpoints.filter((point) =>
    Boolean(point.halted_at) || point.scanner_stale !== false || point.scanner_lag !== "0" || !point.last_successful_scan_at ||
    point.failing !== false,
  ).length;
}

export function waited(since: string | null, now: number): string {
  return minutesText(since === null ? NaN : Math.floor((now - Date.parse(since)) / 60000));
}

export function minutesText(minutes: number): string {
  if (!Number.isFinite(minutes)) return "";
  if (minutes < 60) return `${Math.max(minutes, 0)} min`;
  if (minutes < 1440) return `${Math.floor(minutes / 60)} h`;
  return `${Math.floor(minutes / 1440)} d`;
}
