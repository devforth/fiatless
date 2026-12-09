// The Assets page: every coin and its deployments as GET /admin/api/deployments reads them (chain_assets, coins).
import { shortAddress } from "../shared/addressDisplay.js";
import { assetStateLabel, identityOf } from "./addToken.js";
import { networkTitle } from "../shared/chainHue.js";

export type CatalogCoin = { id: string; code: string; name: string; symbol: string };
export type Deployment = {
  id: string;
  coin_id: string;
  network_id: string;
  network_name: string;
  network: string | null;
  chain_code: string;
  standard: string;
  decimals: number | null;
  identity: unknown;
  state: string;
  deposit: boolean;
  withdraw: boolean;
  sweep: boolean;
};
export type DeploymentsResponse = { coins: CatalogCoin[]; deployments: Deployment[] };

export function networkLabel(network: { name: string; network: string | null }): string {
  const mode = network.network ? network.network.charAt(0) + network.network.slice(1).toLowerCase() : "";
  return mode ? `${network.name} · ${mode}` : network.name;
}

export const CAPABILITIES = [
  ["Deposits", "deposit"],
  ["Payouts", "withdraw"],
  ["Sweeps", "sweep"],
] as const;

export type CapabilityMark = { label: string; word: string; quiet: string; on: boolean };

/** On everywhere is a grey check with no word; on nowhere says Off; on some says how many. */
export function capabilityMark(label: string, on: number, total: number): CapabilityMark {
  const word = total === 0 ? "—" : on === total ? "" : on === 0 ? "Off" : `${on} of ${total}`;
  return { label, word, quiet: total > 0 && on === total ? "On" : "", on: on > 0 };
}

const STANDARDS: Record<string, string> = {
  native: "",
  evm_erc20: "ERC-20",
  tron_trc10: "TRC-10",
  tron_trc20: "TRC-20",
  solana_spl: "SPL",
  solana_token_2022: "Token-2022",
  xrpl_issued: "Issued",
};

/** BSC calls ERC-20 BEP-20; a standard this console does not know keeps its own spelling. */
export function standardName(standard: string, chainCode: string): string {
  return standard === "evm_erc20" && chainCode === "bsc" ? "BEP-20" : (STANDARDS[standard] ?? standard);
}

export type DeploymentLine = {
  id: string;
  networkId: string;
  title: string;
  chain: string;
  pending: string;
  contract: string | null;
  short: string;
  caps: CapabilityMark[];
  standard: string;
  decimals: string;
};

export function deploymentLine(deployment: Deployment): DeploymentLine {
  const identity = identityOf(deployment.identity);
  const contract = deployment.standard === "native" || identity === "native" ? null : identity;
  return {
    id: deployment.id,
    networkId: deployment.network_id,
    chain: deployment.network_name,
    title: networkTitle(deployment.network_name, deployment.network),
    pending: deployment.state === "active" ? "" : assetStateLabel(deployment.state),
    contract,
    short: contract === null ? "" : shortAddress(contract),
    caps: CAPABILITIES.map(([label, key]) => capabilityMark(label, deployment[key] ? 1 : 0, 1)),
    standard: standardName(deployment.standard, deployment.chain_code),
    decimals: deployment.decimals === null ? "" : `${deployment.decimals} decimals`,
  };
}

export type AssetRow = {
  coin: CatalogCoin;
  lines: DeploymentLine[];
  single: DeploymentLine | null;
  networks: string;
  caps: CapabilityMark[];
  source: string;
  price: string;
  priced: boolean;
};

export type AssetQuery = { search: string; pricing: "all" | "priced" | "off"; descending: boolean };

/**
 * One row per coin with its deployments by network. prices: each coin code's current USD price text or null; sources:
 * each code's counting sources, or null where they could not be read.
 */
export function assetRows(
  answer: DeploymentsResponse,
  prices: ReadonlyMap<string, string | null>,
  sources: ReadonlyMap<string, number> | null,
  query: AssetQuery,
): AssetRow[] {
  const wanted = query.search.trim().toLowerCase();
  return answer.coins
    .map((coin) => {
      const lines = answer.deployments
        .filter((deployment) => deployment.coin_id === coin.id)
        .map(deploymentLine)
        .sort((a, b) => a.title.localeCompare(b.title, "en", { sensitivity: "base" }));
      const price = prices.get(coin.code) ?? null;
      const counted = sources?.get(coin.code) ?? 0;
      // Two contracts of one coin on one network are two lines on one network.
      const networks = new Set(lines.map((line) => line.networkId)).size;
      return {
        coin,
        lines,
        single: networks === 1 ? lines[0] : null,
        networks: networks === 1 ? lines[0].title : networks ? `${networks} networks` : "No networks",
        caps: CAPABILITIES.map(([label, key]) =>
          capabilityMark(
            label,
            answer.deployments.filter((deployment) => deployment.coin_id === coin.id && deployment[key]).length,
            lines.length,
          ),
        ),
        source:
          sources === null ? "—" : counted === 0 ? "No source" : `${counted} ${counted === 1 ? "source" : "sources"}`,
        price: price ?? "—",
        priced: price !== null,
      };
    })
    .filter(
      (row) =>
        (!wanted || `${row.coin.symbol} ${row.coin.name} ${row.coin.code}`.toLowerCase().includes(wanted)) &&
        (query.pricing === "all" || (query.pricing === "priced") === row.priced),
    )
    .sort(
      (a, b) =>
        (query.descending ? -1 : 1) *
        (a.coin.symbol.localeCompare(b.coin.symbol) || a.coin.code.localeCompare(b.coin.code)),
    );
}

/** "8 assets on 6 networks": what the rows show. */
export function assetsText(rows: readonly AssetRow[]): string {
  const networks = new Set(rows.flatMap((row) => row.lines.map((line) => line.networkId))).size;
  return `${rows.length} ${rows.length === 1 ? "asset" : "assets"} on ${networks} ${networks === 1 ? "network" : "networks"}`;
}
