// A copy of permissions.ts's lookup: the custom/ bundle cannot import from above it (a test keeps the two identical).
// A button is not a gate: this only decides rendering; routes and resources enforce.

export const WILDCARD = "*";

type SessionLike = { permissions?: unknown } | null | undefined;

export function permissionsOf(adminUser: unknown): ReadonlySet<string> {
  const raw = (adminUser as SessionLike)?.permissions;
  if (!Array.isArray(raw)) return new Set();
  return new Set(raw.filter((key): key is string => typeof key === "string" && key.length > 0));
}

export function can(adminUser: unknown, key: string): boolean {
  const granted = permissionsOf(adminUser);
  return granted.has(WILDCARD) || granted.has(key);
}

export function canAny(adminUser: unknown, keys: readonly string[]): boolean {
  return keys.some((key) => can(adminUser, key));
}
