// The Users page's rules. Rendering only: the resource hooks and the doors refuse on their own.
import { WILDCARD, can, permissionsOf } from "../shared/can.js";
import { keysFrom, selectionFrom } from "./rolePermissions.js";

export type Account = { id: string; email: string; role: unknown; created_at?: unknown };
export type RoleRow = { name: string; label?: unknown; permissions?: unknown };
export type SortKey = "email" | "role";

// "Operator — treasury and network operations" reads as "Operator"; a role the viewer cannot read, by its key.
export function roleTitle(role: RoleRow | undefined, name: string): string {
  const label = typeof role?.label === "string" ? role.label.split(" — ")[0].trim() : "";
  return label || (name ? name[0].toUpperCase() + name.slice(1).replaceAll("_", " ") : "");
}

export function shownAccounts<T extends Account>(
  accounts: readonly T[],
  view: { q: string; sort: SortKey; up: boolean },
  titleOf: (roleName: string) => string,
): T[] {
  const needle = view.q.trim().toLowerCase();
  const key = (account: T) => (view.sort === "role" ? titleOf(roleKey(account)) : account.email);
  return accounts
    .filter((account) => !needle || account.email.toLowerCase().includes(needle))
    .sort((a, b) => (key(a).localeCompare(key(b)) || a.email.localeCompare(b.email)) * (view.up ? 1 : -1));
}

/** A foreign key arrives as a string or as { pk, label }. */
export function roleKey(account: { role: unknown }): string {
  const role = account.role;
  if (typeof role === "string") return role;
  return role && typeof role === "object" && "pk" in role ? String((role as { pk: unknown }).pk ?? "") : "";
}

const administers = (role: RoleRow | undefined) =>
  ["admin_roles:edit", "admin_roles:show"].every((key) => can({ permissions: keysFrom(role?.permissions) }, key));

/** The one account left that can edit roles (lockout.ts refuses to remove it; the database fence holds it too). */
export function lastAdministrator<T extends Account>(
  account: T,
  accounts: readonly T[],
  roleOf: (account: T) => RoleRow | undefined,
): boolean {
  return administers(roleOf(account)) && accounts.filter((other) => administers(roleOf(other))).length === 1;
}

/** The role grants what the viewer lacks: editing, resetting or deleting such an account is refused (refuseIfAmplifying). */
export function outranks(viewer: unknown, role: RoleRow | undefined, catalog: readonly string[]): boolean {
  const mine = permissionsOf(viewer);
  if (mine.has(WILDCARD)) return false;
  const keys = keysFrom(role?.permissions);
  return keys.includes(WILDCARD) || [...selectionFrom(keys, catalog)].some((key) => !mine.has(key));
}

export function grantsText(role: RoleRow | undefined, catalog: readonly string[]): string {
  if (!role) return "";
  const keys = keysFrom(role.permissions);
  return keys.includes(WILDCARD) ? "All" : `${selectionFrom(keys, catalog).size} of ${catalog.length}`;
}

export const sessionsText = (open: number) => (open > 0 ? `${open} open` : "None");

export type UserAct = { id: "edit" | "reset" | "end" | "delete"; label: string; note: string };

/** The User dialog's More actions: present for the key that runs it, muted with its reason when it cannot run. */
export function userActs(
  viewer: unknown,
  about: { self: boolean; outranked: boolean; lastAdmin: boolean; otherSessions: number | null },
): UserAct[] {
  const outranked = about.outranked && !about.self ? "Outranks you" : "";
  const acts: UserAct[] = [];
  if (can(viewer, "admin_users:edit")) acts.push({ id: "edit", label: "Edit", note: outranked });
  // Nobody resets their own second factor: a stolen session plus the password would enrol the thief's device.
  if (!about.self && can(viewer, "custom:twofa.reset")) acts.push({ id: "reset", label: "Reset 2FA", note: outranked });
  // Your own other sessions need no key; another account's need custom:sessions.manage.
  if (about.self || can(viewer, "custom:sessions.manage")) {
    acts.push({
      id: "end",
      label: about.self ? "End other sessions" : "End sessions",
      note: outranked || (about.otherSessions === 0 ? "None open" : ""),
    });
  }
  if (can(viewer, "admin_users:delete"))
    acts.push({ id: "delete", label: "Delete", note: about.lastAdmin ? "Last admin" : outranked });
  return acts;
}

// The resource's own rules (src/resources/adminuser.ts), checked here only to answer before the round trip.
const EMAIL = /^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$/;
const STRONG = /^(?=.*[a-z])(?=.*[A-Z])(?=.*\d).{12,}$/;

export function inviteRefusal(form: { email: string; password: string }, keepsPassword = false): string {
  if (!EMAIL.test(form.email.trim())) return "Enter a valid email";
  if ((form.password || !keepsPassword) && !STRONG.test(form.password))
    return "Use 12+ characters with upper, lower, digit";
  return "";
}
