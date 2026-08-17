import { randomUUID } from "node:crypto";

/**
 * Immutable evidence of what a human did in the console.
 *
 * The console's mutations used to leave nothing behind. Chain configuration
 * went to the backend under a static service key, so the backend's own audit
 * row could only ever name the key; admin_users create/edit/delete went
 * straight to the table and named nobody at all. Either way the trail could
 * say WHAT changed and never WHO changed it.
 *
 * Every console mutation now writes one row here BEFORE it is applied, naming
 * the authenticated session's human. Before rather than after, deliberately:
 * these hooks are not in the mutation's transaction, so the only orderings
 * available are "evidence, then maybe no change" and "change, then maybe no
 * evidence". The first is the safe one — an over-recorded attempt is a
 * question an operator can answer, an unrecorded change is not.
 *
 * `audit_events` is append-only in the database -- a migration 8 trigger on the
 * migration 7 table -- and a second trigger,
 * `enforce_console_audit_namespace`, restricts what this identity may insert,
 * so a row written here cannot later be edited away, and the console cannot
 * forge evidence for a worker or for an action outside its own namespace.
 */

/** Every action written from here starts with this. The database enforces it:
 * `enforce_console_audit_namespace` rejects any other action from this identity. */
export const CONSOLE_AUDIT_ACTION_PREFIX = "admin_console.";

export interface ConsoleAuditSink {
  create(record: Record<string, unknown>): Promise<{ ok: boolean; error?: string }>;
}

export interface ConsoleAuditEntry {
  /** The authenticated session performing the action. */
  adminUser: { pk?: string | null; dbUser?: { email?: unknown; id?: unknown; role?: unknown } };
  /** Action suffix, e.g. "admin_users.create". The namespace prefix is added here. */
  action: string;
  targetType: string;
  targetId: string;
  before?: Record<string, unknown> | null;
  after?: Record<string, unknown> | null;
  metadata?: Record<string, unknown>;
}

/**
 * Key names whose values never belong in an audit row. The console has already
 * shipped one plaintext-credential leak (into stdout, via a logged update
 * object); an audit table is a worse place for the same mistake, because it is
 * append-only and readable by every console user.
 */
const SECRET_KEY_PATTERN = /pass|secret|token|hash|credential/i;

export function redactSecrets(
  state: Record<string, unknown> | null | undefined,
): Record<string, unknown> | null {
  if (!state) return null;
  const safe: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(state)) {
    safe[key] = SECRET_KEY_PATTERN.test(key) ? "[redacted]" : value;
  }
  return safe;
}

/**
 * The human's stable identity, or a refusal.
 *
 * There is no fallback to "system", to the service key, or to the empty
 * string. An action nobody can be named for is an action this console does not
 * perform: writing an unattributed row would restore exactly the property this
 * whole file exists to remove.
 */
export function actorOf(adminUser: ConsoleAuditEntry["adminUser"]): string {
  const email = adminUser?.dbUser?.email;
  if (typeof email === "string" && email.trim() !== "") return email.trim();
  const id = adminUser?.dbUser?.id ?? adminUser?.pk;
  if (typeof id === "string" && id.trim() !== "") return id.trim();
  throw new Error("Refusing an unattributed console action: the session names no admin user.");
}

/**
 * Builds the row. Exported so the tests can assert its exact shape without a
 * database, and so the shape is defined in one place rather than at each call.
 *
 * `occurred_at` is absent on purpose. `enforce_console_audit_namespace` stamps
 * it from clock_timestamp() for this identity, so the recorded time is the
 * database's and an admin container with a skewed clock cannot reorder the
 * trail.
 */
export function buildConsoleAuditRow(
  entry: ConsoleAuditEntry,
  id: string = randomUUID(),
): Record<string, unknown> {
  const action = entry.action.trim();
  if (action === "") throw new Error("A console audit row requires an action.");
  // `String(undefined)` is "undefined", which is not empty — so an absent id
  // has to be rejected by identity, not by trimming. Evidence that points at a
  // target nobody can look up is the same as no evidence.
  if (
    entry.targetType.trim() === "" ||
    entry.targetId === undefined ||
    entry.targetId === null ||
    String(entry.targetId).trim() === ""
  ) {
    throw new Error("A console audit row requires a target type and id.");
  }
  return {
    id,
    actor_type: "admin_user",
    actor_id: actorOf(entry.adminUser),
    action: action.startsWith(CONSOLE_AUDIT_ACTION_PREFIX)
      ? action
      : `${CONSOLE_AUDIT_ACTION_PREFIX}${action}`,
    target_type: entry.targetType,
    target_id: String(entry.targetId),
    before_state: redactSecrets(entry.before),
    after_state: redactSecrets(entry.after),
    metadata: {
      ...(entry.metadata ?? {}),
      actor_role: entry.adminUser?.dbUser?.role ?? null,
    },
  };
}

export async function recordConsoleAudit(
  events: ConsoleAuditSink,
  entry: ConsoleAuditEntry,
): Promise<void> {
  const row = buildConsoleAuditRow(entry);
  const result = await events.create(row);
  if (!result?.ok) {
    throw new Error(
      `Could not record console audit evidence${result?.error ? `: ${result.error}` : "."}`,
    );
  }
}

/**
 * Wraps a mutation hook so it refuses when the evidence cannot be written.
 * Returns AdminForth's `{ ok, error }` shape, so a failed audit write shows the
 * operator why the change did not happen instead of failing silently.
 */
export async function guardWithAudit(
  events: ConsoleAuditSink,
  entry: ConsoleAuditEntry,
): Promise<{ ok: boolean; error?: string }> {
  try {
    await recordConsoleAudit(events, entry);
  } catch (error: unknown) {
    return { ok: false, error: error instanceof Error ? error.message : String(error) };
  }
  return { ok: true };
}
