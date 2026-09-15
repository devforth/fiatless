/**
 * The roles a deployment starts with, and the one place their grants are
 * decided.
 *
 * WHY THIS IS CODE AND NOT SQL. Migration 19 seeds `security_admin` alone,
 * because the foreign key it adds cannot go on while a live account names a
 * role that does not exist. Writing `observer` and `operator` out in SQL as
 * well would put fifty-odd permission keys in a second file, drifting from the
 * vocabulary the day a key is renamed -- and a stale key in a seeded role is
 * silent: the role simply stops holding a door nobody notices is shut.
 *
 * WHY THE GRANTS ARE DERIVED. Fifty keys hand-listed here would rot the same
 * way. The rules below are short enough to read in one sitting, and the shape
 * they produce is pinned by permissions.test.ts against a literal list written
 * out by hand -- so a change in these rules lands as a diff in a list somebody
 * has to accept, not as a silent widening.
 *
 * The two roles are a STARTING POINT. Their grants are rows from the moment
 * they are created, and the console's role editor owns them afterwards; nothing
 * here reconciles an existing role back to this file. Boot creates what is
 * missing and touches nothing else, so an operator whose permissions were
 * tuned last month still has them tomorrow.
 */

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

/**
 * Who holds an account, and who may grant one, is the duty this console keeps
 * apart from the rest. Neither seeded role below reaches these two resources;
 * `security_admin` does, by holding everything.
 */
const IDENTITY_RESOURCES = new Set(["admin_users", "admin_roles"]);

const READ_ACTIONS: readonly ResourceAction[] = RESOURCE_ACTIONS.filter(
  (action) => !MUTATING_ACTIONS.includes(action),
);

/**
 * The doors an operator holds.
 *
 * `confirmation_policy.configure` is deliberately absent and is the one
 * configuration door the operator does not get. How many confirmations a
 * deposit needs decides when customer money counts as final; lowering it
 * releases funds a reorg can still take back. The owner asked for that to sit
 * with the security administrator, and this is where that decision now lives.
 */
const OPERATOR_DOORS = [
  "reference.read",
  "blockchains.configure",
  "rate_sources.configure",
  "withdrawals.create",
  "sweeps.run",
] as const;

/**
 * The sensitive fields an observer keeps: NONE.
 *
 * This list was briefly `["wallets.address"]`, on the reasoning that
 * `public.wallets` holds the deployment's own treasury address -- published on
 * the chain by every transaction it makes -- and that withholding it leaves the
 * Wallets screen showing nothing but timestamps. The first half of that is
 * wrong and it is worth writing down why, because the screen really does look
 * broken and the temptation to grant it back will come again.
 *
 * `public.wallets` is not the treasury table, it is the HD DERIVATION table.
 * `ensureMainWallet` writes the index-0 row; the wallet manager writes one
 * index>=1 row per allocated deposit address, and `deposit_wallets.wallet_id`
 * is a UNIQUE foreign key to `wallets(id)`. So every active deposit wallet has
 * a `wallets` row carrying the customer's address, and
 * `wallets:list` + `field:wallets.address` is a strict SUPERSET of the
 * `field:deposit_wallets.address` withheld two lines below it. Granting it
 * handed an observer every customer deposit address in the deployment, through
 * the screen that looked least interesting.
 *
 * A thin Wallets list is the honest rendering of a role that may not read
 * addresses: that screen is ABOUT addresses. If it needs to be useful to an
 * auditor, the answer is another column on it, not this key.
 */
const OBSERVER_FIELDS: readonly string[] = [];

export interface SeedRole {
  readonly name: string;
  readonly label: string;
  readonly permissions: string[];
}

/**
 * The starting grants of the two seeded roles.
 *
 * OBSERVER reads every screen except the two identity tables, and holds none of
 * the sensitive fields (see OBSERVER_FIELDS). That is the one place these seeds
 * differ from the matrix this console shipped with, where an address column was
 * simply a column: an auditor can follow every transaction through the system,
 * and read who changed what in the audit trail, without reading the
 * counterparty addresses or the recorded payloads. Granting them back is twelve
 * ticks in one section of the matrix.
 *
 * OPERATOR is the observer plus the money and configuration work: the sensitive
 * fields (you cannot check a payout destination you cannot see), every
 * non-identity write the console offers, and four of the five high-risk doors.
 */
export function seedRoleGrants(input: CatalogInput): SeedRole[] {
  const observer: string[] = [];
  const operator: string[] = [];

  for (const resource of input.resources) {
    const id = resourceIdOf(resource);
    if (id === "" || IDENTITY_RESOURCES.has(id)) continue;
    const gateable = gateableActions(resource);
    for (const action of gateable) {
      const key = resourceKey(id, action);
      if (READ_ACTIONS.includes(action)) observer.push(key);
      operator.push(key);
    }
  }

  for (const page of input.pages) {
    observer.push(pageKey(page.path));
    operator.push(pageKey(page.path));
  }

  observer.push(doorKey("reference.read"));
  for (const door of OPERATOR_DOORS) operator.push(doorKey(door));

  for (const field of SENSITIVE_FIELDS) {
    const key = fieldKey(field.resourceId, field.column);
    operator.push(key);
    if (OBSERVER_FIELDS.some((kept) => kept === `${field.resourceId}.${field.column}`)) {
      observer.push(key);
    }
  }

  return [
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

/**
 * The narrow slice of the roles table this needs, so the rule above is testable
 * without a database. bootstrapAdmin.ts takes the same shape for the same
 * reason.
 */
export interface SeedRoleStore {
  get(name: string): Promise<unknown | null>;
  create(record: SeedRole): Promise<{ ok: boolean; error?: string }>;
  /** Fills a placeholder row migration 19 wrote. See seedConsoleRoles. */
  fill(name: string, permissions: string[]): Promise<{ ok: boolean; error?: string }>;
}

/**
 * Create the seeded roles that are absent, FILL the ones migration 19 left
 * empty, and leave every other row exactly as it is.
 *
 * THE FILL ARM exists because of the upgrade path. On a database that already
 * held an `observer` account, migration 19 has to write an `observer` row
 * before it can add the foreign key -- so the row exists, with no permissions,
 * and "create if absent" would never touch it: the role would be permanently
 * empty and its holders permanently locked out of everything. An empty seeded
 * role is therefore treated as the placeholder it is.
 *
 * The one thing this gets wrong is a human who deliberately empties `observer`
 * rather than deleting it; the next boot fills it again. That is a strange way
 * to express "this role may do nothing" -- deleting the role says it better --
 * and the trade buys a correct upgrade for every deployment that has one.
 * Grants are never otherwise reconciled: a tuned role survives redeploys.
 *
 * A failure is reported, not thrown: a console that will not start because a
 * convenience role could not be written is worse than a console with one role.
 * `security_admin` always exists -- migration 19 wrote it, with `*` -- so the
 * console is usable whatever happens here.
 */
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
