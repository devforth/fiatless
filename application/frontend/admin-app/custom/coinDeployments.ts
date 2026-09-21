import { foreignKeyOf } from "./addressDisplay.js";
import { identityOf, type NetworkAsset } from "./addToken.js";

export type CatalogNetwork = { id: string; name: string; network: string; logo_url?: string; symbol?: string; chain_code?: string };
export type CatalogToken = Record<string, unknown> & { id: string; type: string; contract_address: string | null; decimals: number | null };
export type CoinDeployment = { id: string; networkId: string; standard: string; contract: string; decimals: number | null; asset: NetworkAsset | null };

export function networkLabel(network: CatalogNetwork): string {
  const mode = network.network ? network.network.charAt(0) + network.network.slice(1).toLowerCase() : "";
  return mode ? `${network.name} · ${mode}` : network.name;
}

/** A logical coin may have multiple contracts on one network; join by identity too. */
export function deploymentsFor(coinId: string, tokens: CatalogToken[], assets: NetworkAsset[]): CoinDeployment[] {
  const remaining = assets.filter((asset) => asset.coin_id === coinId);
  const identityKey = (value: string) => /^0x[0-9a-f]{40}$/i.test(value) ? value.toLowerCase() : value;
  const rows = tokens.filter((token) => foreignKeyOf(token, "coin_id") === coinId).map((token) => {
    const networkId = foreignKeyOf(token, "blockchain_id") || "";
    const contract = token.contract_address || "native";
    const index = remaining.findIndex((asset) => asset.network_id === networkId && identityKey(identityOf(asset.onchain_identity)) === identityKey(contract));
    const asset = index >= 0 ? remaining.splice(index, 1)[0] : null;
    return { id: token.id, networkId, standard: asset?.standard || token.type, contract, decimals: asset?.decimals ?? token.decimals, asset };
  });
  return [...rows, ...remaining.map((asset) => ({ id: asset.id, networkId: asset.network_id, standard: asset.standard, contract: identityOf(asset.onchain_identity), decimals: asset.decimals, asset }))];
}
