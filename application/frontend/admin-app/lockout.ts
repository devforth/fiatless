// Floor: some account must still be able to edit roles. Ceiling: nobody grants more than they hold.

import { WILDCARD, can, grantsOf, permissionsOf, resourceKey } from "./permissions.js";

// Edit needs show too: AdminForth loads the record through the show gate before the edit form renders.
// Must match the DB trigger enforce_console_role_administration, which is the real fence.
export const ROLE_ADMINISTRATION_KEYS = [
  resourceKey("admin_roles", "edit"),
  resourceKey("admin_roles", "show"),
] as const;

export const ROLE_ADMINISTRATION_KEY = ROLE_ADMINISTRATION_KEYS[0];

// Without this, admin_users:edit is a takeover: move any account to security_admin and set its password.
// No database fence needed: it compares the actor's own grants with the target's.
export function amplification(
  actor: ReadonlySet<string>,
  target: readonly string[],
): string[] {
  if (actor.has(WILDCARD)) return [];
  return [...new Set(target.filter((key) => !actor.has(key)))].sort();
}

// Callers check both sides: raising an account into a stronger role, and editing one that already is.
export async function refuseIfAmplifying(
  view: AccountsView,
  actor: unknown,
  roleName: string | null | undefined,
  what: string,
): Promise<{ ok: false; error: string } | null> {
  if (typeof roleName !== "string" || roleName.length === 0) return null;
  const held = permissionsOf(actor);
  if (held.has(WILDCARD)) return null;

  const roles = await view.roles();
  const target = roles.find((role) => role.name === roleName);
  if (!target) return null;

  const beyond = amplification(held, grantsOf(target));
  if (beyond.length === 0) return null;
  return {
    ok: false,
    error:
      `${what} needs permissions your own role does not hold: ` +
      `${beyond.slice(0, 4).join(", ")}${beyond.length > 4 ? ` (and ${beyond.length - 4} more)` : ""}. ` +
      "An account cannot hand out, or take over, more than it holds.",
  };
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
  users(): Promise<readonly AccountRow[]>;
  roles(): Promise<readonly RoleRow[]>;
}

/** `user.role: null` means the account is deleted. */
export interface ProposedChange {
  readonly role?: { readonly name: string; readonly permissions: readonly string[] };
  readonly user?: { readonly id: string; readonly role: string | null };
}

// Counts accounts, not roles: a role nobody holds administers nothing.
export async function roleAdministratorsAfter(
  view: AccountsView,
  change: ProposedChange = {},
): Promise<number> {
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
    error:
      `${what} would leave no account able to edit roles ` +
      `(${ROLE_ADMINISTRATION_KEYS.join(" and ")}), and nobody could grant it back from ` +
      `the console. Grant them to another account first.`,
  };
}
