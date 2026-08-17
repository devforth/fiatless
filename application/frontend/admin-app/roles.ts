/**
 * The console's authorization matrix.
 *
 * Before this file the console had one privilege level — `superadmin` — copied
 * as a private helper into five resources, three of which never used their
 * copy. "Least privilege" cannot be reviewed when the policy is scattered, so
 * it lives here once: every role, every privileged action, and the exact grant
 * between them. Resources and routes both consume this table, and
 * roles.test.ts asserts every cell of it plus the absence of any console
 * mutation that is not in it.
 *
 * The database is the outer boundary, not this file. AdminForth connects as
 * `fiatless_admin`, which holds SELECT on the operator read model, CRUD on
 * `admin_users`, and INSERT on `audit_events` restricted to the
 * `admin_console.` namespace. No role defined here can widen
 * that: a route bug cannot make the console write a withdrawal, because the
 * grant does not exist.
 */

export const ADMIN_ROLES = ["observer", "operator", "security_admin"] as const;

export type AdminRole = (typeof ADMIN_ROLES)[number];

/**
 * Every privileged thing the console can do.
 *
 * `console.read` is the operator read model — chains, withdrawals, cases,
 * checkpoints, audit events. All three roles hold it: a console nobody can
 * read is not a console. The separation is in what a role may CHANGE, and in
 * who may see the identity table.
 */
export const ADMIN_ACTIONS = [
  "console.read",
  "blockchains.configure",
  "admin_users.read",
  "admin_users.create",
  "admin_users.edit",
  "admin_users.delete",
] as const;

export type AdminAction = (typeof ADMIN_ACTIONS)[number];

/**
 * The matrix. Separation of duty is deliberate and runs both ways: the human
 * who configures a network cannot grant themselves or anybody else access, and
 * the human who administers access cannot configure a network. Neither can
 * quietly become the other without a second person.
 */
const GRANTS: Readonly<Record<AdminRole, readonly AdminAction[]>> = {
  observer: ["console.read"],
  operator: ["console.read", "blockchains.configure"],
  security_admin: [
    "console.read",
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
 * Fail closed. An unrecognised role string — a legacy `superadmin` row, a typo,
 * a null — grants nothing rather than everything. The `ck_admin_users_role`
 * CHECK makes such a row impossible to write; this makes one that somehow
 * exists harmless.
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
 * An `allowedActions` entry bound to one action. AdminForth calls it per
 * request with the authenticated user, so the check is on the session rather
 * than on anything the browser sent.
 */
export function allowedFor(action: AdminAction) {
  return async ({ adminUser }: { adminUser: { dbUser?: { role?: unknown } } }): Promise<boolean> =>
    can(roleOf(adminUser), action);
}
