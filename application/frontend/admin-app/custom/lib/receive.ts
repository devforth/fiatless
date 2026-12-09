// Receive, coin first: the coins the treasuries take, the networks that carry each, and which one is chosen.
import { networkTitle } from "../shared/chainHue.js";
import { formatAssetAmount } from "../shared/exactDecimal.js";
import type { Shortfall } from "../shared/treasuryReceive.js";

/** An asset of GET /admin/api/receive/options. */
export type ReceiveAsset = { asset_id: string; coin_id: string; symbol: string; name?: string; standard: string };
export type ReceiveNetwork = {
  network_id: string;
  name: string;
  network: string;
  chain_code: string;
  assets: ReceiveAsset[];
};

export type CoinNetwork = { id: string; title: string; chain: string; tagged: boolean };
export type Coin = { id: string; symbol: string; name: string; networks: CoinNetwork[] };

// The XRPL treasury is an account of its own, so a transfer to it carries no tag: the page says so.
const TAGGED = new Set(["xrpl", "xrp"]);

/** Each coin once, in the order the networks list them (a network's native coin first), with the networks carrying it. */
export function receiveCoins(networks: ReceiveNetwork[]): Coin[] {
  const coins = new Map<string, Coin>();
  for (const network of networks) {
    const carried: CoinNetwork = {
      id: network.network_id,
      title: networkTitle(network.name, network.network),
      chain: network.name,
      tagged: TAGGED.has(String(network.chain_code).toLowerCase()) || TAGGED.has(String(network.name).toLowerCase()),
    };
    const assets = [...network.assets].sort(
      (a, b) => Number(b.standard === "native") - Number(a.standard === "native"),
    );
    for (const asset of assets) {
      const coin = coins.get(asset.coin_id) ?? {
        id: asset.coin_id,
        symbol: asset.symbol,
        name: asset.name ?? "",
        networks: [],
      };
      if (!coin.name && asset.name) coin.name = asset.name;
      if (!coin.networks.some((entry) => entry.id === carried.id)) coin.networks.push(carried);
      coins.set(asset.coin_id, coin);
    }
  }
  return [...coins.values()];
}

/** A coin on one network takes it; on several, only an explicit choice among them: no default, no address. */
export function chosenNetwork(coin: Coin | null, wanted: string | null): CoinNetwork | null {
  if (!coin) return null;
  if (coin.networks.length === 1) return coin.networks[0];
  return coin.networks.find((network) => network.id === wanted) ?? null;
}

/** What a link asks for: ?coin= picks that coin, ?network= alone picks the network and its native coin. */
export function preselected(
  coins: Coin[],
  networks: ReceiveNetwork[],
  query: { coin?: unknown; network?: unknown },
): { coin: string | null; network: string | null } {
  const coinId = typeof query.coin === "string" ? query.coin : "";
  const networkId = typeof query.network === "string" ? query.network : "";
  const byCoin = coins.find((coin) => coin.id === coinId);
  if (byCoin)
    return { coin: byCoin.id, network: byCoin.networks.some((network) => network.id === networkId) ? networkId : null };
  const network = networks.find((entry) => entry.network_id === networkId);
  const native = network?.assets.find((asset) => asset.standard === "native") ?? network?.assets[0];
  return native ? { coin: native.coin_id, network: networkId } : { coin: null, network: null };
}

/** The coins a search finds, by symbol or name, ignoring case. */
export function findCoins(coins: Coin[], search: string): Coin[] {
  const wanted = search.trim().toLowerCase();
  return wanted === "" ? coins : coins.filter((coin) => `${coin.symbol} ${coin.name}`.toLowerCase().includes(wanted));
}

export function sendOnly(coin: Coin, network: CoinNetwork): string {
  return `Send only ${coin.symbol} on ${network.title}`;
}

/** A row of /overview/attention's payouts. */
export type WaitingPayout = { id: string; status: string; chain_asset_id: string; external_id?: string | null };

/**
 * The payout this top-up would fund: the chosen coin's shortfall on the chosen network. One payout is named by its
 * reference and leads to its page (payout: its id, when the viewer may open it); several are counted and lead to the list.
 */
export function payoutDue(input: {
  shortfalls: Shortfall[];
  payouts: WaitingPayout[];
  networks: ReceiveNetwork[];
  coin: Coin | null;
  network: CoinNetwork | null;
  canOpen: boolean;
}): { what: string; short: string; payout: string | null } | null {
  const { coin, network } = input;
  if (!coin || !network) return null;
  const assets =
    input.networks
      .find((entry) => entry.network_id === network.id)
      ?.assets.filter((asset) => asset.coin_id === coin.id) ?? [];
  const item = input.shortfalls.find(
    (entry) => entry.network_id === network.id && assets.some((asset) => asset.asset_id === entry.asset_id),
  );
  if (!item) return null;
  const waiting = input.payouts.filter(
    (payout) => payout.status === "queued" && payout.chain_asset_id === item.asset_id,
  );
  const one = item.queued_count === 1 && waiting.length === 1 ? waiting[0] : null;
  const amount = formatAssetAmount(item.shortfall);
  return {
    what: one
      ? one.external_id
        ? `Payout ${one.external_id}`
        : "Payout waiting"
      : `${item.queued_count} payouts waiting`,
    short: `${amount.text}${amount.truncated ? "…" : ""} ${item.symbol} short`,
    payout: one && input.canOpen ? one.id : null,
  };
}
