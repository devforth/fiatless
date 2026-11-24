import { can } from "./can.js";
import { CONSOLE_BASE_URL } from "./consoleUrl.js";

type CatalogApi = (request: { path: string; method: "POST"; body: Record<string, unknown> }) => Promise<{ data?: unknown[]; total?: number; error?: string } | null | undefined>;

/** Read the whole registry through its resource gates, including all pages. */
export async function catalogResource<T>(callAdminForthApi: CatalogApi, adminUser: unknown, resourceId: string, sort: string): Promise<T[]> {
  if (!can(adminUser, `${resourceId}:list`)) throw new Error(`Your role cannot read ${resourceId}.`);
  const rows: T[] = [];
  for (;;) {
    const response = await callAdminForthApi({
      path: "/get_resource_data", method: "POST",
      body: { source: "list", resourceId, filters: [], sort: [{ field: sort, direction: "asc" }], limit: 100, offset: rows.length },
    });
    if (!response || response.error || !Array.isArray(response.data)) {
      throw new Error(response?.error || `Could not read ${resourceId}.`);
    }
    rows.push(...response.data as T[]);
    if (response.data.length === 0 || (typeof response.total === "number" ? rows.length >= response.total : response.data.length < 100)) return rows;
  }
}

/** A network of the console's catalog; confirmation is its active rule, null before one is set. */
export type CatalogNetwork = {
  id: string;
  name: string;
  network: string | null;
  chain_code: string;
  explorer_url: string | null;
  confirmation: { version: number; mode: string; required_confirmation_count: number | null; target_phase: string | null } | null;
};

/** An asset of the console's catalog: deposit and withdraw are what a person enabled, not what runs here. */
export type CatalogAsset = {
  id: string;
  network_id: string;
  coin_id: string;
  coin_code: string;
  symbol: string;
  name: string;
  logo_url: string | null;
  standard: string;
  decimals: number | null;
  state: string;
  deposit: boolean;
  withdraw: boolean;
};

/** This mode's networks and assets, read from the console's own tables (GET /admin/api/catalog). */
export async function consoleCatalog(adminUser: unknown): Promise<{ networks: CatalogNetwork[]; assets: CatalogAsset[] }> {
  if (!can(adminUser, "custom:reference.read")) throw new Error("Your role cannot read the catalog.");
  const response = await fetch(`${CONSOLE_BASE_URL}/api/catalog`, { cache: "no-store", signal: AbortSignal.timeout(15000) });
  const body = await response.json().catch(() => null);
  if (!response.ok || !Array.isArray(body?.networks) || !Array.isArray(body?.assets)) {
    throw new Error(body?.error || `Could not read the catalog (${response.status}).`);
  }
  return { networks: body.networks, assets: body.assets };
}
