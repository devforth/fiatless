/**
 * The two invariants a permission system cannot be allowed to break: somebody
 * must still be able to hand out permissions (THE FLOOR), and nobody may hand
 * out more than they hold (THE CEILING).
 *
 * Every door that can break it is the same door in four disguises -- editing a
 * role's grants, changing an account's role, deleting an account, and deleting a
 * role -- so all four ask this one question: after the change, how many accounts
 * can still edit roles? Zero means the console has locked its own operators out,
 * recoverable only with a database client, and the answer is a refusal with a
 * sentence that says what happened.
 *
 * The console this was modelled on has no check of this kind anywhere, and it
 * is the failure nobody notices in review: every individual edit looks
 * reasonable, and the last one in the sequence is indistinguishable from the
 * first until the page stops loading.
 */

import { WILDCARD, can, grantsOf, permissionsOf, resourceKey } from "./permissions.js";

/**
 * What it takes to actually repair the others: not just the write, but the read
 * that lets you open the editor and see what you are changing.
 *
 * `admin_roles:edit` alone would satisfy a count while leaving its holder
 * unable to reach the page -- AdminForth loads the record through the show
 * gate before the edit form renders -- so an account that technically holds
 * the write and cannot use it would have been counted as the console's way out.
 *
 * Mirrored in migration 19's `enforce_console_role_administration`, which is
 * the actual fence; permissions.test.ts asserts the two lists match.
 */
export const ROLE_ADMINISTRATION_KEYS = [
  resourceKey("admin_roles", "edit"),
  resourceKey("admin_roles", "show"),
] as const;

/** The write half, named for messages. */
export const ROLE_ADMINISTRATION_KEY = ROLE_ADMINISTRATION_KEYS[0];

/**
 * THE CEILING, as distinct from the floor above.
 *
 * `admin_users:edit` used to be harmless on its own: under the compile-time
 * matrix only `security_admin` held it, and that role already held every
 * action. Roles are composable rows now, and `admin_users:edit` is an ordinary
 * tickable cell -- so the obvious "helpdesk, can reset a password" role was
 * silently a full-takeover role. Two moves, neither of which the floor guard
 * looks at:
 *
 *   1. move any account to `security_admin`, which holds `*` and always exists
 *      because migration 19 seeds it;
 *   2. set that account's password in the same save (`password` is writable on
 *      edit -- it is only hidden from show, list and filter) and log in as it.
 *
 * So an account may not hand out, or seize, a permission it does not itself
 * hold. `amplification` answers "what would the actor be granting beyond
 * itself"; holding `*` amplifies nothing, and a target holding `*` amplifies
 * everything.
 *
 * Unlike the floor, this one does NOT need a database fence: it compares the
 * actor's own grants against the target's, so a concurrent second edit can only
 * be refused by the same rule rather than combined with the first into
 * something neither allowed.
 */
export function amplification(
  actor: ReadonlySet<string>,
  target: readonly string[],
): string[] {
  if (actor.has(WILDCARD)) return [];
  return [...new Set(target.filter((key) => !actor.has(key)))].sort();
}

/**
 * Refuses an identity change that would give somebody -- including the actor --
 * a permission the actor does not hold.
 *
 * BOTH SIDES of an edit are checked by the caller, and that is the point:
 * raising an account INTO a stronger role is one attack, and editing an account
 * that is ALREADY stronger (its password, its email) is the same attack run
 * backwards. A role name with no row grants nothing, so it amplifies nothing.
 */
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

/**
 * The change being proposed, as an overlay on current state.
 *
 * `role` replaces that role's grants (a role edit). `user` replaces one
 * account's role, or removes the account entirely when `role` is null (a role
 * reassignment, or a deletion). Both may be given at once; nothing here needs
 * it, but nothing here forbids it either.
 */
export interface ProposedChange {
  readonly role?: { readonly name: string; readonly permissions: readonly string[] };
  readonly user?: { readonly id: string; readonly role: string | null };
}

/**
 * How many accounts could edit roles if the change were applied.
 *
 * Counted over accounts rather than over roles on purpose: a role that grants
 * role administration and that nobody holds administers nothing, and deleting
 * it is harmless. What matters is whether a human can still log in and fix
 * things.
 */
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
      // A null role is a deleted account: it holds nothing and can repair
      // nothing.
      roleName = change.user.role;
    }
    if (!roleName) continue;
    const grants = grantsByRole.get(roleName);
    if (grants && ROLE_ADMINISTRATION_KEYS.every((key) => can(grants, key))) administrators += 1;
  }

  return administrators;
}

/**
 * The refusal a console door returns, or null when the change is safe.
 *
 * The message names the permission rather than the role, because the fix is to
 * grant it somewhere else first and that is not obvious from "operation not
 * allowed".
 */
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
