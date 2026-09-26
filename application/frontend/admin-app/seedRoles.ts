// Starting grants for the seeded roles: created when missing, never reconciled once the console owns them.

import {
  DOORS,
  MUTATING_ACTIONS,
  RESOURCE_ACTIONS,
  SENSITIVE_FIELDS,
  type CatalogInput,
  type ResourceAction,
  doorKey,
  fieldKey,
  gateableActions,
  grantsOf,
  pageKey,
  resourceIdOf,
  resourceKey,
} from "./permissions.js";

// Separation of duties: no seeded role reaches accounts, roles or assistant transcripts; only security_admin (*) does.
const SECURITY_ADMIN_RESOURCES = new Set(["admin_users", "admin_roles", "agent_sessions", "agent_turns"]);

const READ_ACTIONS: readonly ResourceAction[] = RESOURCE_ACTIONS.filter(
  (action) => !MUTATING_ACTIONS.includes(action),
);

// confirmation_policy.configure is deliberately absent: it decides when deposits are final, so it stays with security_admin.
// So is treasury.count: it credits the ledger, and an operator gets it only by an explicit grant.
const OPERATOR_DOORS = [
  "reference.read",
  "balances.read",
  "blockchains.configure",
  "rate_sources.configure",
  "withdrawals.create",
  "sweeps.run",
  "treasury_incidents.acknowledge",
] as const;

// Merchant staff (finance, support): the money screens, paying out included, and nothing technical.
const MERCHANT_RESOURCES = new Set(["payments", "withdrawals", "deposit_wallets"]);
const MERCHANT_PAGES = new Set(["/overview"]);
const MERCHANT_DOORS = ["reference.read", "balances.read", "withdrawals.create"] as const;
const MERCHANT_FIELDS = new Set([
  "deposit_wallets.address",
  "payments.deposit_address",
  "payments.sender_address",
  "withdrawals.destination_address",
  "withdrawals.destination_memo",
  "withdrawals.destination_tag",
]);

// Empty on purpose. wallets is the HD derivation table, so field:wallets.address exposes every
// customer deposit address, not just the treasury; a thin Wallets list is the price.
const OBSERVER_FIELDS: readonly string[] = [];

export interface SeedRole {
  readonly name: string;
  readonly label: string;
  readonly permissions: string[];
}

export function seedRoleGrants(input: CatalogInput): SeedRole[] {
  const merchant: string[] = [];
  const observer: string[] = [];
  const operator: string[] = [];

  for (const resource of input.resources) {
    const id = resourceIdOf(resource);
    if (id === "" || SECURITY_ADMIN_RESOURCES.has(id)) continue;
    const gateable = gateableActions(resource);
    for (const action of gateable) {
      const key = resourceKey(id, action);
      if (READ_ACTIONS.includes(action)) observer.push(key);
      if (READ_ACTIONS.includes(action) && MERCHANT_RESOURCES.has(id)) merchant.push(key);
      operator.push(key);
    }
  }

  for (const page of input.pages) {
    observer.push(pageKey(page.path));
    operator.push(pageKey(page.path));
    if (MERCHANT_PAGES.has(page.path)) merchant.push(pageKey(page.path));
  }

  observer.push(doorKey("reference.read"), doorKey("balances.read"));
  for (const door of MERCHANT_DOORS) merchant.push(doorKey(door));
  for (const door of OPERATOR_DOORS) operator.push(doorKey(door));

  for (const field of SENSITIVE_FIELDS) {
    const key = fieldKey(field.resourceId, field.column);
    operator.push(key);
    if (MERCHANT_FIELDS.has(`${field.resourceId}.${field.column}`)) merchant.push(key);
    if (OBSERVER_FIELDS.some((kept) => kept === `${field.resourceId}.${field.column}`)) {
      observer.push(key);
    }
  }

  return [
    {
      name: "merchant",
      label: "Merchant — payments, payouts and customers",
      permissions: [...merchant].sort(),
    },
    {
      name: "observer",
      label: "Observer — read only",
      permissions: [...observer].sort(),
    },
    {
      name: "operator",
      label: "Operator — treasury and network operations",
      permissions: [...operator].sort(),
    },
  ];
}

/** Every door exists in the vocabulary; this catches a typo in the list above. */
export function unknownDoorsIn(names: readonly string[]): string[] {
  const known = new Set(DOORS.map((door) => door.door));
  return names.filter((name) => !known.has(name));
}

export interface SeedRoleStore {
  get(name: string): Promise<unknown | null>;
  create(record: SeedRole): Promise<{ ok: boolean; error?: string }>;
  fill(name: string, permissions: string[]): Promise<{ ok: boolean; error?: string }>;
}

// An empty seeded role is the migration's placeholder and gets filled (a deliberately emptied one is refilled too).
// Failures are reported, not thrown: security_admin always exists, so the console still starts.
export async function seedConsoleRoles(
  store: SeedRoleStore,
  roles: readonly SeedRole[],
): Promise<{
  created: string[];
  filled: string[];
  failed: { name: string; error: string }[];
}> {
  const created: string[] = [];
  const filled: string[] = [];
  const failed: { name: string; error: string }[] = [];

  for (const role of roles) {
    const existing = await store.get(role.name);
    if (!existing) {
      const result = await store.create(role);
      if (result.ok) created.push(role.name);
      else failed.push({ name: role.name, error: result.error ?? "unknown error" });
      continue;
    }
    if (grantsOf(existing as { permissions?: unknown }).length > 0) continue;
    const result = await store.fill(role.name, role.permissions);
    if (result.ok) filled.push(role.name);
    else failed.push({ name: role.name, error: result.error ?? "unknown error" });
  }

  return { created, filled, failed };
}
