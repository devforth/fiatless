import { randomUUID } from "node:crypto";

/**
 * Immutable evidence of what a human did in the console. Every console
 * mutation writes one row here BEFORE it is applied, naming the authenticated
 * session's human: these hooks are not in the mutation's transaction, and an
 * over-recorded attempt is a question an operator can answer while an
 * unrecorded change is not. `audit_events` is append-only in the database, and
 * `enforce_console_audit_namespace` restricts what this identity may insert.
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
 * Key names whose values never belong in an audit row: the table is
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
 * The human's stable identity, or a refusal: there is no fallback to "system"
 * or the service key, because an unattributed row would restore the property
 * this file exists to remove.
 */
export function actorOf(adminUser: ConsoleAuditEntry["adminUser"]): string {
  const email = adminUser?.dbUser?.email;
  if (typeof email === "string" && email.trim() !== "") return email.trim();
  const id = adminUser?.dbUser?.id ?? adminUser?.pk;
  if (typeof id === "string" && id.trim() !== "") return id.trim();
  throw new Error("Refusing an unattributed console action: the session names no admin user.");
}

/**
 * Builds the row; exported so tests can assert its shape without a database.
 * `occurred_at` is absent: `enforce_console_audit_namespace` stamps it from
 * clock_timestamp(), so a skewed admin clock cannot reorder the trail.
 */
export function buildConsoleAuditRow(
  entry: ConsoleAuditEntry,
  id: string = randomUUID(),
): Record<string, unknown> {
  const action = entry.action.trim();
  if (action === "") throw new Error("A console audit row requires an action.");
  // `String(undefined)` is "undefined", not empty, so an absent id is rejected
  // by identity rather than by trimming.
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
 * Refuses a mutation when the evidence cannot be written, in AdminForth's
 * `{ ok, error }` shape so the operator sees why the change did not happen.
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
