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

/** The runtime catalog uses cursors and only includes networks running here. */
export async function runtimeCatalog<T>(adminUser: unknown, path: "assets" | "networks"): Promise<T[]> {
  if (!can(adminUser, "custom:reference.read")) throw new Error("Your role cannot read the runtime catalog.");
  const rows: T[] = [];
  let cursor = "";
  const seen = new Set<string>();
  do {
    const query = new URLSearchParams({ limit: "100" });
    if (cursor) query.set("cursor", cursor);
    const response = await fetch(`${CONSOLE_BASE_URL}/api/${path}?${query}`, { cache: "no-store", signal: AbortSignal.timeout(15000) });
    const body = await response.json();
    if (!response.ok || !Array.isArray(body.data)) throw new Error(body.error || `Could not read ${path} (${response.status}).`);
    rows.push(...body.data);
    cursor = typeof body.page?.next_cursor === "string" ? body.page.next_cursor : "";
    if (cursor && seen.has(cursor)) throw new Error(`Could not finish reading ${path}.`);
    seen.add(cursor);
  } while (cursor);
  return rows;
}
