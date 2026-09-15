// Which blockchains a console running in this mode is allowed to show.
//
// The catalog carries both networks of every chain -- `blockchains` holds a
// MAINNET row and a testnet row for each of the six families -- while a
// deployment runs exactly one MODE (runtimeAdmission.ts). Presenting a Nile
// transaction on a mainnet console shows play money as real, and presenting a
// mainnet row on a testnet console shows real money on a screen operators
// treat as disposable. Neither is a judgement to leave to a filter an operator
// can clear, so this decides the set and the resource applies it server-side
// to every request.
//
// Browser-safe on purpose, like the rest of custom/: the hook runs in Node and
// a component may want the same answer without asking the server twice.

import type { AdminRuntimeMode } from "../runtimeAdmission.js";

/** The `network` value that means "the real network of this chain". */
export const MAINNET_NETWORK = "MAINNET";

/**
 * True when this catalog row is a chain's real network.
 *
 * Exact match, no trimming and no case folding: every row is written by
 * internal/constants/db_init.go or by the Add EVM Chain door, both of which
 * spell it uppercase, and a value that does not match exactly is not a
 * mainnet row this console is willing to vouch for. The six testnet spellings
 * (NILE, SEPOLIA, TESTNET, SIGNET, DEVNET) are deliberately not enumerated --
 * a seventh added tomorrow must read as a testnet without an edit here, and
 * the failure that matters is a testnet row passing as mainnet, not the
 * reverse.
 */
export function isMainnetNetwork(network: unknown): boolean {
  return network === MAINNET_NETWORK;
}

/**
 * The blockchain ids a console in `mode` may show, out of the rows given.
 *
 * Returns a list, never null, and an empty list is a real answer meaning "no
 * blockchain qualifies" -- the caller must turn that into a filter that
 * matches nothing. Dropping the filter because the list came back empty is
 * the one bug this whole module exists to prevent: it would widen a mainnet
 * console to every testnet row at exactly the moment something is wrong.
 *
 * An unrecognised mode yields nothing for the same reason. readAdminRuntimeConfig
 * refuses to boot on one, so this is the second fence, not the first.
 */
export function inModeBlockchainIds(
  mode: AdminRuntimeMode,
  rows: readonly { id?: unknown; network?: unknown }[],
): string[] {
  return collectInModeIds(mode, rows);
}

/**
 * A blockchain id no row can carry, used to spell "nothing qualifies".
 *
 * @adminforth/connector-postgres renders an IN filter as one placeholder per
 * element (dist/index.js, getFilterString), so an empty value array becomes
 * `"blockchain_id" IN ()` -- a syntax error, not an empty result. The nil uuid
 * is a valid uuid the catalog never mints, so the fence stays closed and the
 * screen reads as empty instead of as an error the operator may be tempted to
 * dismiss.
 */
export const NO_BLOCKCHAIN = "00000000-0000-0000-0000-000000000000";

/**
 * The virtual column the Network filter is spelled on.
 *
 * Virtual because no column of public.wallet_transactions carries it: a row's
 * network lives on its blockchain. AdminForth builds the filter panel from
 * `showIn.filter` alone, so the operator gets a real dropdown, and the resource
 * hook turns their choice into the `blockchain_id IN (...)` the view can
 * actually answer -- removing this filter before the connector sees a column
 * that does not exist.
 */
export const NETWORK_MODE_FIELD = "network_mode";

/** The dropdown the operator picks from. */
export const NETWORK_MODE_ENUM = [
  { value: "testnet", label: "Testnet" },
  { value: "mainnet", label: "Mainnet" },
] as const;

/**
 * The mode a request is asking for: the operator's choice, or the
 * deployment's own when they have not made one.
 *
 * `fallback` is what makes the filter a default rather than a fence -- an
 * operator who clears the Network filter gets their own deployment's network
 * back, not every network. A value that is not one of the two modes also falls
 * back, because a filter nobody can satisfy should not quietly widen the view.
 */
export function requestedNetworkMode(filters: unknown, fallback: AdminRuntimeMode): AdminRuntimeMode {
  if (!Array.isArray(filters)) return fallback;
  for (const filter of filters) {
    if (filter?.field !== NETWORK_MODE_FIELD) continue;
    if (filter?.value === "mainnet" || filter?.value === "testnet") return filter.value;
  }
  return fallback;
}

/**
 * The value for the `blockchain_id IN (...)` filter this mode allows.
 *
 * Always at least one element. Callers append this as an extra top-level
 * filter rather than replacing the operator's own: AdminForth ANDs the
 * top-level array together (adminforth/dist/modules/restApi.js, normalizedFilters),
 * so an operator filtering to one blockchain still gets their filter,
 * intersected with this one by the database.
 */
export function modeBlockchainFilterValue(
  mode: AdminRuntimeMode,
  rows: readonly { id?: unknown; network?: unknown }[],
): string[] {
  const ids = collectInModeIds(mode, rows);
  return ids.length > 0 ? ids : [NO_BLOCKCHAIN];
}

function collectInModeIds(
  mode: AdminRuntimeMode,
  rows: readonly { id?: unknown; network?: unknown }[],
): string[] {
  if (mode !== "mainnet" && mode !== "testnet") return [];
  const wantMainnet = mode === "mainnet";
  const ids: string[] = [];
  for (const row of rows) {
    if (typeof row?.id !== "string" || row.id.length === 0) continue;
    if (isMainnetNetwork(row.network) === wantMainnet) ids.push(row.id);
  }
  return ids;
}
