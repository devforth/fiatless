import { AsyncLocalStorage } from "node:async_hooks";
import { randomUUID } from "node:crypto";
import { isIP } from "node:net";
import type { IncomingMessage, ServerResponse } from "node:http";
import { logSafe } from "./logSafe.js";

// Written before each mutation (the hooks are outside its transaction): an over-recorded attempt beats an unrecorded change.

/** Enforced by the DB trigger validate_console_audit_namespace. */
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

const redactedEntries = (value: object): Record<string, unknown> =>
  Object.fromEntries(
    Object.entries(value).map(([key, inner]) => [key, SECRET_KEY_PATTERN.test(key) ? "[redacted]" : redacted(inner)]),
  );

// Below the top, plain objects and arrays only: a Date or a Buffer keeps its own serialisation.
function redacted(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(redacted);
  return value !== null && typeof value === "object" && [Object.prototype, null].includes(Object.getPrototypeOf(value))
    ? redactedEntries(value)
    : value;
}

export function redactSecrets(state: Record<string, unknown> | null | undefined): Record<string, unknown> | null {
  return state ? redactedEntries(state) : null;
}

// ck_audit_events_target_id_length allows 255 characters, which PostgreSQL counts as characters.
const TARGET_ID_LIMIT = 255;

// A door answers this when its evidence cannot be written: the store's own words can name tables, columns and roles.
export const AUDIT_UNWRITTEN = "This change could not be recorded, so it was not made. Try again.";

/** Where a console write came from, kept on its audit row: audit_events.request_id, source_ip and user_agent. */
export type AuditSource = { request_id: string; source_ip: string | null; user_agent: string | null };

const sources = new AsyncLocalStorage<AuditSource>();

// The terminator's client-address header when the deployment names one (ADMINFORTH_CLIENT_IP_HEADER), else the peer;
// the last entry of a list is the one the terminator added. Not an address (inet would refuse the row): none.
export function sourceIpOf(req: Pick<IncomingMessage, "headers" | "socket">, clientIpHeader?: string): string | null {
  const named = clientIpHeader ? req.headers[clientIpHeader.toLowerCase()] : undefined;
  const raw = clientIpHeader ? (typeof named === "string" ? named.split(",").at(-1) : "") : req.socket?.remoteAddress;
  const address = (raw ?? "").trim().replace(/^::ffff:(?=\d+\.\d+\.\d+\.\d+$)/, "");
  return isIP(address) ? address : null;
}

/** Each request's source, read by every audit row written while it runs; its id goes back as X-Request-ID. */
export function auditSources(clientIpHeader?: string) {
  return (req: IncomingMessage, res: ServerResponse, next: () => void): void => {
    const source: AuditSource = {
      request_id: randomUUID(),
      source_ip: sourceIpOf(req, clientIpHeader),
      user_agent: req.headers["user-agent"]?.slice(0, 512) || null,
    };
    res.setHeader("X-Request-ID", source.request_id);
    sources.run(source, next);
  };
}

/** The running request's source; null at startup and in background work. */
export const auditSource = (): AuditSource | null => sources.getStore() ?? null;

// No fallback to "system" or the service key: an unattributed row defeats the audit.
export function actorOf(adminUser: ConsoleAuditEntry["adminUser"]): string {
  const email = adminUser?.dbUser?.email;
  if (typeof email === "string" && email.trim() !== "") return email.trim();
  const id = adminUser?.dbUser?.id ?? adminUser?.pk;
  if (typeof id === "string" && id.trim() !== "") return id.trim();
  throw new Error("Refusing an unattributed console action: the session names no admin user.");
}

// No occurred_at: the DB stamps it, so a skewed container clock cannot reorder the trail.
export function buildConsoleAuditRow(entry: ConsoleAuditEntry, id: string = randomUUID()): Record<string, unknown> {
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
  const accountId = entry.adminUser?.dbUser?.id;
  return {
    id,
    actor_type: "admin_user",
    actor_id: actorOf(entry.adminUser),
    action: action.startsWith(CONSOLE_AUDIT_ACTION_PREFIX) ? action : `${CONSOLE_AUDIT_ACTION_PREFIX}${action}`,
    target_type: entry.targetType,
    target_id: [...String(entry.targetId)].slice(0, TARGET_ID_LIMIT).join(""),
    before_state: redactSecrets(entry.before),
    after_state: redactSecrets(entry.after),
    metadata: {
      ...(entry.metadata ?? {}),
      actor_role: entry.adminUser?.dbUser?.role ?? null,
      // The account's id, which a rename cannot change: actor_id is its e-mail.
      ...(accountId ? { actor_account_id: String(accountId) } : {}),
    },
    ...auditSource(),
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
    throw new Error(`Could not record console audit evidence${result?.error ? `: ${result.error}` : "."}`);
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
  console.error(`console audit ${String(row.action)} was not written: ${logSafe(cause)}`);
  return { ok: false, error: AUDIT_UNWRITTEN };
}
