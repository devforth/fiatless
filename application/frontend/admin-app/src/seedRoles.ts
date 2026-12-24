// Starting grants for the seeded roles: created when missing, never reconciled once the console owns them.

import { AdminForthFilterOperators, type IAdminForth } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "./consoleAudit.js";
import { validateGrants } from "./resources/admin_roles.js";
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
  pageKey,
  resourceIdOf,
  resourceKey,
} from "./permissions.js";

// Separation of duties: no seeded role reaches accounts, roles or assistant transcripts; only security_admin (*) does.
const SECURITY_ADMIN_RESOURCES = new Set(["admin_users", "admin_roles", "agent_sessions", "agent_turns"]);

const READ_ACTIONS: readonly ResourceAction[] = RESOURCE_ACTIONS.filter((action) => !MUTATING_ACTIONS.includes(action));

// confirmation_policy.configure is deliberately absent: it decides when deposits are final, so it stays with security_admin.
// So is treasury.count: it credits the ledger, and an operator gets it only by an explicit grant.
// So is webhooks.private_addresses: it opens this server's own network to any URL a key registers.
// So are withdrawals.approve, which approver holds too, and payout_limits.configure: they decide what leaves the treasury
// without a limit.
// So is coins.price_sources: a coin's price decides what its payouts count against those limits.
// fee_policy.configure: an operator runs an EVM network's payouts and sweeps, so it sets their fee limits too. A
// migration grants it to the seeded operator of an existing install that nobody saved, as one grants sweeps.interval.
const OPERATOR_DOORS = [
  "reference.read",
  "balances.read",
  "blockchains.configure",
  "fee_policy.configure",
  "rate_sources.configure",
  "withdrawals.create",
  "sweeps.run",
  "sweeps.interval",
  "treasury_incidents.acknowledge",
  "lane_items.return",
  "treasury.receive",
  "webhooks.read",
  "webhooks.manage",
] as const;

// Merchant staff (finance, support): the money screens, paying out included, their webhooks, and nothing technical.
// treasury.receive: a payout waiting for funds needs someone who can top the treasury up. A migration grants it, and the
// webhook keys, to the seeded roles of an existing install that nobody saved.
const MERCHANT_RESOURCES = new Set(["payments", "withdrawals", "deposit_wallets"]);
const MERCHANT_PAGES = new Set(["/overview"]);
const MERCHANT_DOORS = [
  "reference.read",
  "balances.read",
  "withdrawals.create",
  "treasury.receive",
  "webhooks.read",
  "webhooks.manage",
] as const;
const MERCHANT_FIELDS = new Set([
  "deposit_wallets.address",
  "payments.deposit_address",
  "payments.sender_address",
  "withdrawals.destination_address",
  "withdrawals.destination_tag",
]);

// Sees payouts and approves or rejects the ones that wait; it requests none. Literal, so no new key reaches it.
const APPROVER_KEYS = [
  "custom:reference.read",
  "custom:withdrawals.approve",
  "field:withdrawals.destination_address",
  "field:withdrawals.destination_tag",
  "page:/overview",
  "withdrawals:filter",
  "withdrawals:list",
  "withdrawals:show",
];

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

  observer.push(doorKey("reference.read"), doorKey("balances.read"), doorKey("webhooks.read"));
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
    {
      name: "approver",
      label: "Approver — approves or rejects payouts that wait",
      permissions: [...APPROVER_KEYS],
    },
  ];
}

/** Every door exists in the vocabulary; this catches a typo in the list above. */
export function unknownDoorsIn(names: readonly string[]): string[] {
  const known = new Set(DOORS.map((door) => door.door));
  return names.filter((name) => !known.has(name));
}

// No human starts the console: its own writes are attributed to this actor.
export const CONSOLE_STARTUP_ACTOR = "console-startup";

type Outcome = { ok: boolean; error?: string };

export interface SeedRoleStore {
  get(name: string): Promise<{ label?: unknown; permissions?: unknown } | null>;
  create(record: SeedRole): Promise<Outcome>;
  validate(permissions: string[]): { ok: true; permissions: string[] } | { ok: false; error: string };
  /** Written before the change; a failed record stops it. */
  audit(record: SeedRole): Promise<Outcome>;
}

// Creates a missing seeded role; an existing one is never touched, emptied or not.
// Failures are reported, not thrown: security_admin always exists.
export async function seedConsoleRoles(
  store: SeedRoleStore,
  roles: readonly SeedRole[],
): Promise<{
  created: string[];
  failed: { name: string; error: string }[];
}> {
  const created: string[] = [];
  const failed: { name: string; error: string }[] = [];

  for (const role of roles) {
    if (await store.get(role.name)) continue;
    const validated = store.validate(role.permissions);
    if (!validated.ok) {
      failed.push({ name: role.name, error: validated.error });
      continue;
    }
    const record = { ...role, permissions: validated.permissions };
    const audited = await store.audit(record);
    const result = audited.ok ? await store.create(record) : audited;
    if (!result.ok) failed.push({ name: role.name, error: result.error ?? "unknown error" });
    else created.push(role.name);
  }

  return { created, failed };
}

// The store index.ts seeds through, over the console's own data API and audit trail.
export function consoleRoleStore(admin: IAdminForth): SeedRoleStore {
  const roles = () => admin.resource("admin_roles");
  return {
    get: (name) => roles().get([{ field: "name", operator: AdminForthFilterOperators.EQ, value: name }]),
    create: (record) => roles().create(record as never),
    validate: (permissions) => validateGrants(admin, permissions),
    audit: (record) =>
      guardWithAudit(admin.resource("audit_events") as unknown as ConsoleAuditSink, {
        adminUser: { pk: CONSOLE_STARTUP_ACTOR },
        action: "admin_roles.seed",
        targetType: "admin_role",
        targetId: record.name,
        before: null,
        after: { label: record.label, permissions: record.permissions },
      }),
  };
}
