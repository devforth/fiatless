import type {
  IAdminForth,
  IAdminForthAuthenticatedEndpointHandlerInput,
  IAdminForthAuthenticatedEndpointOptions,
  IHttpServer,
  KeyValueAdapter,
} from "adminforth";
import UserSessionsPlugin from "@adminforth/user-sessions";
import { guardWithAudit, type ConsoleAuditEntry, type ConsoleAuditSink } from "./consoleAudit.js";
import { doorKey, sessionCan } from "./permissions.js";

/** The part of pg's Pool the store uses; the connector's pool is untyped. */
export interface SqlClient {
  query(sql: string, params: unknown[]): Promise<{ rows: Record<string, unknown>[] }>;
}

export const SESSION_COLLECTION = "session";

// Expiry is the database's clock. A revoked row stays until it expires, so a touch racing the revoke cannot revive it.
export const SESSION_SQL = {
  get: `SELECT value FROM public.admin_console_sessions
         WHERE key = $1 AND revoked_at IS NULL AND expires_at > now()`,
  set: `INSERT INTO public.admin_console_sessions (key, value, expires_at)
        VALUES ($1, $2, now() + make_interval(secs => $3))
        ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, expires_at = EXCLUDED.expires_at`,
  sweep: `DELETE FROM public.admin_console_sessions WHERE expires_at <= now()`,
  revoke: `UPDATE public.admin_console_sessions SET revoked_at = now() WHERE key = $1`,
  list: `SELECT key, value FROM public.admin_console_sessions
          WHERE starts_with(key, $1) AND revoked_at IS NULL AND expires_at > now()
          ORDER BY key LIMIT $2`,
  revokeAll: `UPDATE public.admin_console_sessions SET revoked_at = now()
               WHERE starts_with(key, $1) AND revoked_at IS NULL`,
} as const;

const scoped = (key: string, collection?: string) => (collection ? `${collection}:${key}` : key);

export class PgKeyValueAdapter implements KeyValueAdapter {
  constructor(
    private readonly client: () => SqlClient,
    private readonly log: Pick<Console, "error"> = console,
  ) {}

  async get(key: string, collection?: string): Promise<string | null> {
    const { rows } = await this.client().query(SESSION_SQL.get, [scoped(key, collection)]);
    return rows.length > 0 ? String(rows[0].value) : null;
  }

  // Never rejects: two-factors-auth does not await the sign-in, so a rejection would crash the process. Unstored reads as revoked.
  async set(key: string, value: string, expiresInSeconds?: number, collection?: string): Promise<void> {
    try {
      await this.client().query(SESSION_SQL.set, [scoped(key, collection), value, expiresInSeconds ?? null]);
      await this.client().query(SESSION_SQL.sweep, []);
    } catch (error: unknown) {
      this.log.error(`Console sessions: could not store a session: ${error instanceof Error ? error.message : String(error)}`);
    }
  }

  async delete(key: string, collection?: string): Promise<void> {
    await this.client().query(SESSION_SQL.revoke, [scoped(key, collection)]);
  }

  async listByPrefix(prefix: string, limit: number, collection?: string): Promise<Record<string, string>[]> {
    const start = scoped("", collection).length;
    const { rows } = await this.client().query(SESSION_SQL.list, [scoped(prefix, collection), limit]);
    return rows.map((row) => ({ [String(row.key).slice(start)]: String(row.value) }));
  }
}

/** Ends every stored session of an account, one statement for all of them. */
export async function revokeSessionsOf(client: SqlClient, pk: unknown): Promise<void> {
  await client.query(SESSION_SQL.revokeAll, [`${SESSION_COLLECTION}:${pk}:`]);
}

// The plugin's own rule, for the websocket, which never runs its check: a token with no session id predates it.
export async function sessionIsLive(store: Pick<KeyValueAdapter, "get">, adminUser: unknown): Promise<boolean> {
  const { pk, sessionId } = (adminUser ?? {}) as { pk?: unknown; sessionId?: unknown };
  if (!sessionId) return true;
  return Boolean(await store.get(`${pk}:${sessionId}`, SESSION_COLLECTION));
}

/** The TLS terminator's client-address header; unset keeps AdminForth's X-Forwarded-For fallback. */
export function clientIpHeaderOf(environment: Record<string, string | undefined>): string | undefined {
  return environment.ADMINFORTH_CLIENT_IP_HEADER?.trim() || undefined;
}

export const SESSIONS_DOOR = doorKey("sessions.manage");

// Under admin_users, so the audit log's "Users and roles" filter finds them; actions allow no hyphen.
const REVOKES: Readonly<Record<string, string>> = {
  "/plugin/user-sessions/revoke": "admin_users.revoke_session",
  "/plugin/user-sessions/revoke-others": "admin_users.revoke_other_sessions",
};

const mayManageOthers = async (adminUser: unknown) => sessionCan(adminUser, SESSIONS_DOOR);

function revokeAudit(action: string, { adminUser, body }: IAdminForthAuthenticatedEndpointHandlerInput): ConsoleAuditEntry {
  return {
    adminUser: adminUser as ConsoleAuditEntry["adminUser"],
    action,
    targetType: "admin_user",
    targetId: String(body?.userPk ?? adminUser?.pk ?? ""),
    metadata: typeof body?.sessionId === "string" ? { session_id: body.sessionId } : {},
  };
}

// The plugin writes no audit row. As at every door: the grant first, then the row, then the revoke, refused if the row fails.
function withRevokeAudit(server: IHttpServer, audit: () => ConsoleAuditSink): IHttpServer {
  const audited: IHttpServer = Object.create(server);
  audited.endpoint = ((options: IAdminForthAuthenticatedEndpointOptions) => {
    const action = REVOKES[options.path];
    if (!action) return server.endpoint(options);
    const revoke = options.handler;
    return server.endpoint({
      ...options,
      handler: async (input) => {
        const { adminUser, body, response } = input;
        if ((body?.userPk ?? adminUser.pk) !== adminUser.pk && !(await mayManageOthers(adminUser))) {
          response.setStatus(403);
          return { error: "Not allowed to manage sessions of this user" };
        }
        const recorded = await guardWithAudit(audit(), revokeAudit(action, input));
        if (!recorded.ok) {
          response.setStatus(503);
          return { error: recorded.error };
        }
        return revoke(input);
      },
    });
  }) as IHttpServer["endpoint"];
  return audited;
}

export function consoleSessionsPlugin(store: KeyValueAdapter, adminforth: () => IAdminForth): UserSessionsPlugin {
  const plugin = new UserSessionsPlugin({
    keyValueAdapter: store,
    collection: SESSION_COLLECTION,
    // Nothing in front of the console sets a country header it could trust.
    countryHeader: "",
    canManageOtherUsersSessions: mayManageOthers,
  });
  const setup = plugin.setupEndpoints.bind(plugin);
  plugin.setupEndpoints = (server) =>
    setup(withRevokeAudit(server, () => adminforth().resource("audit_events") as unknown as ConsoleAuditSink));
  return plugin;
}
