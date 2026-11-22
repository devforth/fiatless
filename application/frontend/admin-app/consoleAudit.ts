import { randomUUID } from "node:crypto";

// Written before each mutation (the hooks are outside its transaction): an over-recorded attempt beats an unrecorded change.

/** Enforced by the DB trigger enforce_console_audit_namespace. */
export const CONSOLE_AUDIT_ACTION_PREFIX = "admin_console.";

export interface ConsoleAuditSink {
  create(record: Record<string, unknown>): Promise<{ ok: boolean; error?: string }>;
}

export interface ConsoleAuditEntry {
  adminUser: { pk?: string | null; dbUser?: { email?: unknown; id?: unknown; role?: unknown } };
  /** Action suffix, e.g. "admin_users.create". The namespace prefix is added here. */
  action: string;
  targetType: string;
  targetId: string;
  before?: Record<string, unknown> | null;
  after?: Record<string, unknown> | null;
  metadata?: Record<string, unknown>;
}

// The trail is append-only and readable by every console user, so these values never enter it, at any depth.
const SECRET_KEY_PATTERN = /pass|secret|token|hash|credential/i;

const redactedEntries = (value: object): Record<string, unknown> => Object.fromEntries(Object.entries(value)
  .map(([key, inner]) => [key, SECRET_KEY_PATTERN.test(key) ? "[redacted]" : redacted(inner)]));

// Below the top, plain objects and arrays only: a Date or a Buffer keeps its own serialisation.
function redacted(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(redacted);
  return value !== null && typeof value === "object" && [Object.prototype, null].includes(Object.getPrototypeOf(value))
    ? redactedEntries(value)
    : value;
}

export function redactSecrets(
  state: Record<string, unknown> | null | undefined,
): Record<string, unknown> | null {
  return state ? redactedEntries(state) : null;
}

// audit_events.target_id is varchar(255), which PostgreSQL counts in characters.
const TARGET_ID_LIMIT = 255;

// A door answers this when its evidence cannot be written: the store's own words can name tables, columns and roles.
export const AUDIT_UNWRITTEN = "This change could not be recorded, so it was not made. Try again.";

// No fallback to "system" or the service key: an unattributed row defeats the audit.
export function actorOf(adminUser: ConsoleAuditEntry["adminUser"]): string {
  const email = adminUser?.dbUser?.email;
  if (typeof email === "string" && email.trim() !== "") return email.trim();
  const id = adminUser?.dbUser?.id ?? adminUser?.pk;
  if (typeof id === "string" && id.trim() !== "") return id.trim();
  throw new Error("Refusing an unattributed console action: the session names no admin user.");
}

// No occurred_at: the DB stamps it, so a skewed container clock cannot reorder the trail.
export function buildConsoleAuditRow(
  entry: ConsoleAuditEntry,
  id: string = randomUUID(),
): Record<string, unknown> {
  const action = entry.action.trim();
  if (action === "") throw new Error("A console audit row requires an action.");
  // String(undefined) is "undefined", so absence is checked by identity, not by trimming.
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
    target_id: [...String(entry.targetId)].slice(0, TARGET_ID_LIMIT).join(""),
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
  id?: string,
): Promise<void> {
  const row = buildConsoleAuditRow(entry, id);
  const result = await events.create(row);
  if (!result?.ok) {
    throw new Error(
      `Could not record console audit evidence${result?.error ? `: ${result.error}` : "."}`,
    );
  }
}

// `id` lets a door name the row it wrote when the backend must find it.
export async function guardWithAudit(
  events: ConsoleAuditSink,
  entry: ConsoleAuditEntry,
  id?: string,
): Promise<{ ok: boolean; error?: string }> {
  let row: Record<string, unknown>;
  try {
    row = buildConsoleAuditRow(entry, id);
  } catch (error: unknown) {
    // The console's own refusal, such as an unattributed session: it names no database object.
    return { ok: false, error: error instanceof Error ? error.message : String(error) };
  }
  const cause = await events.create(row).then(
    (result) => (result?.ok ? null : result?.error || "no reason given"),
    (error: unknown) => (error instanceof Error ? error.message : String(error)),
  );
  if (cause === null) return { ok: true };
  console.error(`console audit ${String(row.action)} was not written: ${cause}`);
  return { ok: false, error: AUDIT_UNWRITTEN };
}
