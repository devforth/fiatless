// Starting grants for the seeded roles: created when missing, never reconciled once the console owns them.

import { AdminForthFilterOperators, type IAdminForth } from "adminforth";
import { CONSOLE_AUDIT_ACTION_PREFIX, guardWithAudit, type ConsoleAuditSink } from "./consoleAudit.js";
import { SEED_PLACEHOLDER_LABEL, validateGrants } from "./resources/admin_roles.js";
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
  "lane_items.return",
  "treasury.receive",
] as const;

// Merchant staff (finance, support): the money screens, paying out included, and nothing technical.
// treasury.receive: a payout waiting for funds needs someone who can top the treasury up. A migration grants it to the
// seeded roles of an existing install that nobody saved.
const MERCHANT_RESOURCES = new Set(["payments", "withdrawals", "deposit_wallets"]);
const MERCHANT_PAGES = new Set(["/overview"]);
const MERCHANT_DOORS = ["reference.read", "balances.read", "withdrawals.create", "treasury.receive"] as const;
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

// No human starts the console: its own writes are attributed to this actor.
export const CONSOLE_STARTUP_ACTOR = "console-startup";

type Outcome = { ok: boolean; error?: string };

export const PLANTED_PLACEHOLDER =
  "it was created in the Roles editor, so it is not filled. Check who created it and who holds it, then save it under Roles.";

export interface SeedRoleStore {
  get(name: string): Promise<{ label?: unknown; permissions?: unknown } | null>;
  /** The Roles editor created this row, so it is not one of migration 19's placeholders. */
  createdInConsole(name: string): Promise<boolean>;
  create(record: SeedRole): Promise<Outcome>;
  /** Replaces the placeholder's label and permissions in one write. */
  fill(record: SeedRole): Promise<Outcome>;
  validate(permissions: string[]): { ok: true; permissions: string[] } | { ok: false; error: string };
  /** Written before the change; a failed record stops it. */
  audit(record: SeedRole, before: Record<string, unknown> | null): Promise<Outcome>;
}

// Creates a missing seeded role and fills an untouched placeholder. A role an administrator saved is
// theirs, emptied or not. Failures are reported, not thrown: security_admin always exists.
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
    if (existing && (existing.label !== SEED_PLACEHOLDER_LABEL || grantsOf(existing).length > 0)) continue;
    // Planted: whoever holds it was put there against an empty ceiling.
    if (existing && (await store.createdInConsole(role.name))) {
      failed.push({ name: role.name, error: PLANTED_PLACEHOLDER });
      continue;
    }

    const validated = store.validate(role.permissions);
    if (!validated.ok) {
      failed.push({ name: role.name, error: validated.error });
      continue;
    }
    const record = { ...role, permissions: validated.permissions };
    const before = existing ? { label: existing.label, permissions: [] } : null;
    const audited = await store.audit(record, before);
    const result = !audited.ok ? audited : existing ? await store.fill(record) : await store.create(record);
    if (!result.ok) failed.push({ name: role.name, error: result.error ?? "unknown error" });
    else if (existing) filled.push(role.name);
    else created.push(role.name);
  }

  return { created, filled, failed };
}

// The store index.ts seeds through, over the console's own data API and audit trail.
export function consoleRoleStore(admin: IAdminForth): SeedRoleStore {
  const roles = () => admin.resource("admin_roles");
  return {
    get: (name) => roles().get([{ field: "name", operator: AdminForthFilterOperators.EQ, value: name }]),
    // The create hook writes this row before the role; the console role cannot delete it.
    createdInConsole: async (name) =>
      (await admin.resource("audit_events").count([
        { field: "action", operator: AdminForthFilterOperators.EQ, value: `${CONSOLE_AUDIT_ACTION_PREFIX}admin_roles.create` },
        { field: "target_type", operator: AdminForthFilterOperators.EQ, value: "admin_role" },
        { field: "target_id", operator: AdminForthFilterOperators.EQ, value: name },
      ])) > 0,
    create: (record) => roles().create(record as never),
    fill: (record) => roles().update(record.name, { label: record.label, permissions: record.permissions } as never),
    validate: (permissions) => validateGrants(admin, permissions),
    audit: (record, before) =>
      guardWithAudit(admin.resource("audit_events") as unknown as ConsoleAuditSink, {
        adminUser: { pk: CONSOLE_STARTUP_ACTOR },
        action: "admin_roles.seed",
        targetType: "admin_role",
        targetId: record.name,
        before,
        after: { label: record.label, permissions: record.permissions },
      }),
  };
}
