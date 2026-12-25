// Floor: some account must still be able to edit roles. Ceiling: nobody grants more than they hold.

import { AdminForthFilterOperators } from "adminforth";
import type { IAdminForth } from "adminforth";
import {
  WILDCARD,
  can,
  catalogInputFromConfig,
  catalogKeys,
  grantsOf,
  permissionsOf,
  resourceKey,
} from "./permissions.js";

// Edit needs show too: AdminForth loads the record through the show gate before the edit form renders.
// Must match the DB trigger assert_console_role_administration, which is the real fence.
export const ROLE_ADMINISTRATION_KEYS = [
  resourceKey("admin_roles", "edit"),
  resourceKey("admin_roles", "show"),
] as const;

export const ROLE_ADMINISTRATION_KEY = ROLE_ADMINISTRATION_KEYS[0];

// Without this, admin_users:edit is a takeover: move any account to security_admin and set its password.
// No database fence needed: it compares the actor's own grants with the target's.
export function amplification(actor: ReadonlySet<string>, target: readonly string[]): string[] {
  if (actor.has(WILDCARD)) return [];
  return [...new Set(target.filter((key) => !actor.has(key)))].sort();
}

/** Refuses `what` when `keys` hold anything the actor does not; a key outside the catalog grants nothing, `*` apart. */
export function refuseBeyond(
  view: Pick<AccountsView, "catalog">,
  actor: unknown,
  keys: readonly string[],
  what: string,
): { ok: false; error: string } | null {
  const catalog = view.catalog();
  const granting = keys.filter((key) => key === WILDCARD || catalog.has(key));
  const beyond = amplification(permissionsOf(actor), granting);
  if (beyond.length === 0) return null;
  return {
    ok: false,
    error:
      `${what} needs permissions your own role does not hold: ` +
      `${beyond.slice(0, 4).join(", ")}${beyond.length > 4 ? ` (and ${beyond.length - 4} more)` : ""}.`,
  };
}

// Callers check both sides: raising an account into a stronger role, and editing one that already is.
export async function refuseIfAmplifying(
  view: AccountsView,
  actor: unknown,
  role: unknown,
  what: string,
): Promise<{ ok: false; error: string } | null> {
  // As a request sends it: a name, or AdminForth's { label, pk }.
  const roleName = typeof role === "object" && role !== null && "pk" in role ? (role as { pk: unknown }).pk : role;
  if (roleName === undefined || roleName === null || roleName === "") return null;
  // The column is text: a JSON true would be stored as the role named "true", unchecked.
  if (typeof roleName !== "string")
    return { ok: false, error: `${what} is refused: a role is named by its name, as text.` };
  if (permissionsOf(actor).has(WILDCARD)) return null;

  // Read by key: a role missing from a listing is unknown, never allowed.
  const target = await view.role(roleName);
  if (!target) return { ok: false, error: `${what} is refused: no role named "${roleName}" exists.` };
  return refuseBeyond(view, actor, grantsOf(target), what);
}

export interface AccountRow {
  readonly id: string;
  readonly role?: unknown;
}

export interface RoleRow {
  readonly name: string;
  readonly permissions?: unknown;
}

export interface AccountsView {
  /** Every account, uncapped: the floor counts them all. */
  users(): Promise<readonly AccountRow[]>;
  /** Every role, uncapped. */
  roles(): Promise<readonly RoleRow[]>;
  role(name: string): Promise<RoleRow | null>;
  /** Every key the console checks. */
  catalog(): ReadonlySet<string>;
}

export function accountsViewOf(adminforth: IAdminForth): AccountsView {
  return {
    users: () => adminforth.resource("admin_users").list([], undefined, undefined, [], ["id", "role"]),
    roles: () => adminforth.resource("admin_roles").list([], undefined, undefined, [], ["name", "permissions"]),
    role: (name) =>
      adminforth.resource("admin_roles").get([{ field: "name", operator: AdminForthFilterOperators.EQ, value: name }]),
    catalog: () => catalogKeys(catalogInputFromConfig(adminforth.config as never)),
  };
}

/** `user.role: null` means the account is deleted. */
export interface ProposedChange {
  readonly role?: { readonly name: string; readonly permissions: readonly string[] };
  readonly user?: { readonly id: string; readonly role: string | null };
}

// Counts accounts, not roles: a role nobody holds administers nothing.
export async function roleAdministratorsAfter(view: AccountsView, change: ProposedChange = {}): Promise<number> {
  const [users, roles] = await Promise.all([view.users(), view.roles()]);

  const grantsByRole = new Map<string, ReadonlySet<string>>();
  for (const role of roles) {
    grantsByRole.set(role.name, new Set(grantsOf(role)));
  }
  if (change.role) {
    grantsByRole.set(change.role.name, new Set(change.role.permissions));
  }

  let administrators = 0;
  for (const user of users) {
    let roleName = typeof user.role === "string" ? user.role : null;
    if (change.user && change.user.id === user.id) {
      roleName = change.user.role;
    }
    if (!roleName) continue;
    const grants = grantsByRole.get(roleName);
    if (grants && ROLE_ADMINISTRATION_KEYS.every((key) => can(grants, key))) administrators += 1;
  }

  return administrators;
}

export async function refuseIfLastAdministrator(
  view: AccountsView,
  change: ProposedChange,
  what: string,
): Promise<{ ok: false; error: string } | null> {
  const remaining = await roleAdministratorsAfter(view, change);
  if (remaining > 0) return null;
  return {
    ok: false,
    error: `${what} would leave no account able to edit roles. Give role editing to another account first.`,
  };
}
