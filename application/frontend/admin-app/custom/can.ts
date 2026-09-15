/**
 * The permission check, for the console's own Vue components.
 *
 * WHY THIS IS A SECOND COPY. AdminForth bundles `custom/` as its own SPA, and
 * that bundle cannot import from the directory above it -- which is why, before
 * this file existed, ConfirmationPolicyPanel.vue compared `adminUser.dbUser
 * .role` to the literal `"security_admin"` under a comment saying it mirrored
 * roles.ts, and six other panels showed every operator a button they were not
 * allowed to press.
 *
 * What is duplicated here is only the LOOKUP, not the policy: the grants
 * themselves are resolved once per request by the authorize hook in index.ts
 * and arrive on the session as `adminUser.permissions`. permissions.test.ts
 * imports both this file and permissions.ts and asserts they answer
 * identically, including on the wildcard and on a malformed session, so the two
 * cannot drift.
 *
 * A BUTTON IS NOT A GATE. Everything here decides what to render. Every action
 * behind it is refused again by the route or the resource, which is the check
 * that matters; hiding a control the session cannot use is a courtesy to the
 * human, not a security boundary.
 */

export const WILDCARD = "*";

type SessionLike = { permissions?: unknown } | null | undefined;

/** The keys the signed-in human holds. An absent or malformed list is none. */
export function permissionsOf(adminUser: unknown): ReadonlySet<string> {
  const raw = (adminUser as SessionLike)?.permissions;
  if (!Array.isArray(raw)) return new Set();
  return new Set(raw.filter((key): key is string => typeof key === "string" && key.length > 0));
}

export function can(adminUser: unknown, key: string): boolean {
  const granted = permissionsOf(adminUser);
  return granted.has(WILDCARD) || granted.has(key);
}

/** True when the session holds at least one of the keys. */
export function canAny(adminUser: unknown, keys: readonly string[]): boolean {
  return keys.some((key) => can(adminUser, key));
}
