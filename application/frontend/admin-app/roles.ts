/**
 * The console's authorization matrix: every role, every privileged action
 * and the exact grant between them, consumed by resources and routes alike;
 * roles.test.ts asserts every cell. The database is the outer boundary:
 * `fiatless_admin` holds SELECT on the operator read model, CRUD on
 * `admin_users` and INSERT on `audit_events` in the `admin_console.`
 * namespace, so no role defined here can widen that.
 */

export const ADMIN_ROLES = ["observer", "operator", "security_admin"] as const;

export type AdminRole = (typeof ADMIN_ROLES)[number];

/**
 * Every privileged thing the console can do. All three roles hold
 * `console.read`; the separation is in what a role may CHANGE and who may see
 * the identity table.
 */
export const ADMIN_ACTIONS = [
  "console.read",
  "blockchains.configure",
  "rate_sources.configure",
  "withdrawals.create",
  "sweeps.run",
  "admin_users.read",
  "admin_users.create",
  "admin_users.edit",
  "admin_users.delete",
] as const;

export type AdminAction = (typeof ADMIN_ACTIONS)[number];

/**
 * Separation of duty runs both ways: the human who configures a network
 * cannot grant access, and the human who administers access cannot configure
 * a network.
 */
const GRANTS: Readonly<Record<AdminRole, readonly AdminAction[]>> = {
  observer: ["console.read"],
  // Admitting or excluding a market-data source is an operational
  // configuration change, the same kind of duty as configuring a network, so
  // it lands with the operator rather than with the identity administrator.
  // Queueing a withdrawal from the treasury, opening a consolidation session
  // early, or gating an asset are treasury operations, the operator's duty.
  // The owner has deferred a finer permission model; until then these are the
  // cells that decide who may move money from the console.
  operator: ["console.read", "blockchains.configure", "rate_sources.configure", "withdrawals.create", "sweeps.run"],
  // INTERIM, by the owner's decision (2026-09-08): "don't think about
  // permissions for now". The first account is a security_admin, and every
  // door built for it was held by operator alone, so the owner could not use
  // what they had asked for. Until the permission system lands, the identity
  // administrator holds every action. This deliberately suspends the
  // separation-of-duty clause above; roles.test.ts pins the suspension so it
  // is a recorded decision, not drift.
  security_admin: [
    "console.read",
    "blockchains.configure",
    "rate_sources.configure",
    "withdrawals.create",
    "sweeps.run",
    "admin_users.read",
    "admin_users.create",
    "admin_users.edit",
    "admin_users.delete",
  ],
};

export function isAdminRole(value: unknown): value is AdminRole {
  return typeof value === "string" && (ADMIN_ROLES as readonly string[]).includes(value);
}

/**
 * Fail closed: an unrecognised role grants nothing. The `ck_admin_users_role`
 * CHECK makes such a row impossible to write; this makes one harmless.
 */
export function can(role: unknown, action: AdminAction): boolean {
  if (!isAdminRole(role)) return false;
  return GRANTS[role].includes(action);
}

/** The role of the signed-in human, or null when the session carries none. */
export function roleOf(adminUser: { dbUser?: { role?: unknown } } | undefined | null): AdminRole | null {
  const role = adminUser?.dbUser?.role;
  return isAdminRole(role) ? role : null;
}

/**
 * An `allowedActions` entry bound to one action; AdminForth calls it per
 * request with the authenticated user, so the check is on the session.
 */
export function allowedFor(action: AdminAction) {
  return async ({ adminUser }: { adminUser: { dbUser?: { role?: unknown } } }): Promise<boolean> =>
    can(roleOf(adminUser), action);
}
