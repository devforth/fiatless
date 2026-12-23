import { AdminForthFilterOperators } from "adminforth";
import type {
  IAdminForth,
  IAdminForthAuthenticatedEndpointHandlerInput,
  IAdminForthAuthenticatedEndpointOptions,
  IHttpServer,
  IOperationalResource,
  KeyValueAdapter,
} from "adminforth";
import UserSessionsPlugin from "@adminforth/user-sessions";
import { guardWithAudit, type ConsoleAuditEntry, type ConsoleAuditSink } from "./consoleAudit.js";
import { accountsViewOf, refuseIfAmplifying } from "./lockout.js";
import { doorKey, sessionCan } from "./permissions.js";
import { reasonOf } from "./logSafe.js";
import { isUuid } from "../custom/shared/withdrawalForm.js";

/** The part of pg's Pool the store uses; the connector's pool is untyped. */
export interface SqlClient {
  query(sql: string, params: unknown[]): Promise<{ rows: Record<string, unknown>[] }>;
}

export const SESSION_COLLECTION = "session";

// The console's rememberMeDuration, and the longest any session lives: AdminForth signs an unticked sign-in in for a day.
export const SESSION_HOURS = 12;

// Expiry is the database's clock. A revoked row stays until it expires, so a touch racing the revoke cannot revive it,
// and a touch never moves an expiry later.
export const SESSION_SQL = {
  get: `SELECT value FROM public.admin_console_sessions
         WHERE key = $1 AND revoked_at IS NULL AND expires_at > now()`,
  set: `INSERT INTO public.admin_console_sessions (key, value, expires_at)
        VALUES ($1, $2, now() + make_interval(secs => $3))
        ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value,
          expires_at = LEAST(admin_console_sessions.expires_at, EXCLUDED.expires_at)`,
  sweep: `DELETE FROM public.admin_console_sessions WHERE expires_at <= now()`,
  revoke: `UPDATE public.admin_console_sessions SET revoked_at = now() WHERE key = $1`,
  list: `SELECT key, value FROM public.admin_console_sessions
          WHERE starts_with(key, $1) AND revoked_at IS NULL AND expires_at > now()
          ORDER BY key LIMIT $2`,
  revokeAll: `UPDATE public.admin_console_sessions SET revoked_at = now()
               WHERE starts_with(key, $1) AND revoked_at IS NULL AND key <> $2`,
  // Its AI clients' connections go too: a secret one of those sessions made must not outlive them.
  revokeConnections: `DELETE FROM public.mcp_connections WHERE user_id = $1`,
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
      // shortcut: caps every collection, and only sessions are stored (onNewLogin is off); cap by collection before enabling it.
      const seconds = expiresInSeconds === undefined ? null : Math.min(expiresInSeconds, SESSION_HOURS * 3600);
      await this.client().query(SESSION_SQL.set, [scoped(key, collection), value, seconds]);
      await this.client().query(SESSION_SQL.sweep, []);
    } catch (error: unknown) {
      this.log.error(`Console sessions: could not store a session: ${reasonOf(error)}`);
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

/** Ends every stored session of an account but `keep`, one statement for all of them, then every MCP connection. */
export async function revokeSessionsOf(client: SqlClient, pk: unknown, keep?: string): Promise<void> {
  const prefix = `${SESSION_COLLECTION}:${pk}:`;
  await client.query(SESSION_SQL.revokeAll, [prefix, keep ? `${prefix}${keep}` : ""]);
  await client.query(SESSION_SQL.revokeConnections, [String(pk)]);
}

/** The account an id from a request names. Postgres reads a uuid in any case, braced or bare; String(account.id) is its one spelling. */
export async function accountNamed(
  users: Pick<IOperationalResource, "get">,
  id: unknown,
): Promise<Record<string, any> | null> {
  try {
    return await users.get([{ field: "id", operator: AdminForthFilterOperators.EQ, value: id }]);
  } catch (error: unknown) {
    // invalid_text_representation: not a uuid in any spelling, so no account.
    if ((error as { code?: unknown } | null)?.code === "22P02") return null;
    throw error;
  }
}

// The plugin's own rule, for the websocket, which never runs its check. No session id (a token from before sessions, or minted with the secret): no session.
export async function sessionIsLive(store: Pick<KeyValueAdapter, "get">, adminUser: unknown): Promise<boolean> {
  const { pk, sessionId } = (adminUser ?? {}) as { pk?: unknown; sessionId?: unknown };
  if (!sessionId) return false;
  return Boolean(await store.get(`${pk}:${sessionId}`, SESSION_COLLECTION));
}

/** The TLS terminator's client-address header; unset, a public peer's address, else headers any client can send. */
export function clientIpHeaderOf(environment: Record<string, string | undefined>): string | undefined {
  return environment.ADMINFORTH_CLIENT_IP_HEADER?.trim() || undefined;
}

export const SESSIONS_DOOR = doorKey("sessions.manage");

const SESSIONS_PLUGIN_PATHS = "/plugin/user-sessions/";

const REVOKE_ONE = "/plugin/user-sessions/revoke";
const REVOKE_OTHERS = "/plugin/user-sessions/revoke-others";

// Under admin_users, so the audit log's "Users and roles" filter finds them; actions allow no hyphen.
const REVOKES: Readonly<Record<string, string>> = {
  [REVOKE_ONE]: "admin_users.revoke_session",
  [REVOKE_OTHERS]: "admin_users.revoke_other_sessions",
};

const mayManageOthers = async (adminUser: unknown) => sessionCan(adminUser, SESSIONS_DOOR);

function revokeAudit(
  action: string,
  { adminUser, body }: IAdminForthAuthenticatedEndpointHandlerInput,
): ConsoleAuditEntry {
  return {
    adminUser: adminUser as ConsoleAuditEntry["adminUser"],
    action,
    targetType: "admin_user",
    targetId: String(body?.userPk ?? adminUser?.pk ?? ""),
    metadata: typeof body?.sessionId === "string" ? { session_id: body.sessionId } : {},
  };
}

// The plugin keys sessions by the userPk it is sent, as text, and writes no audit row.
// As at every door: the grant, then the account, then the row, then the revoke, refused if the row fails.
function withSessionsDoor(server: IHttpServer, adminforth: () => IAdminForth): IHttpServer {
  const door: IHttpServer = Object.create(server);
  door.endpoint = ((options: IAdminForthAuthenticatedEndpointOptions) => {
    if (!options.path.startsWith(SESSIONS_PLUGIN_PATHS)) return server.endpoint(options);
    // The revoke-by-link routes answer without a session; the console sends no such links (onNewLogin is off).
    if (options.noAuth) return;
    const action = REVOKES[options.path];
    const handle = options.handler;
    return server.endpoint({
      ...options,
      handler: async (input) => {
        const { adminUser, body, response } = input;
        // The audit row keeps the id as it came, and nobody can delete a row.
        if (options.path === REVOKE_ONE && !isUuid(body?.sessionId)) {
          response.setStatus(400);
          return { error: "Not a session id." };
        }
        let named = input;
        if (body?.userPk !== undefined && body.userPk !== adminUser.pk) {
          if (!(await mayManageOthers(adminUser))) {
            // The listing answers { allowed: false } itself.
            if (!action) return handle(input);
            response.setStatus(403);
            return { error: "Not allowed to manage sessions of this user" };
          }
          let account: Record<string, any> | null;
          let outranking: { error: string } | null = null;
          try {
            account = await accountNamed(adminforth().resource("admin_users"), body.userPk);
            // As at the two-factor reset: an account that outranks you keeps its sessions, and you do not see them.
            // No email in the refusal: this door needs no right to read accounts.
            if (account) {
              outranking = await refuseIfAmplifying(
                accountsViewOf(adminforth()),
                adminUser,
                account.role,
                "Managing this account's sessions",
              );
            }
          } catch (error: unknown) {
            // DB errors can name columns and roles: log the cause, answer with a state, never "no such account".
            console.error(`sessions door: the account could not be read: ${reasonOf(error)}`);
            response.setStatus(503);
            return { error: "The account could not be read." };
          }
          if (!account) {
            response.setStatus(404);
            return { error: "No such account." };
          }
          if (outranking) {
            if (!action) return { allowed: false, sessions: [] };
            response.setStatus(403);
            return { error: outranking.error };
          }
          named = { ...input, body: { ...body, userPk: String(account.id) } };
        }
        if (action) {
          const recorded = await guardWithAudit(
            adminforth().resource("audit_events") as unknown as ConsoleAuditSink,
            revokeAudit(action, named),
          );
          if (!recorded.ok) {
            response.setStatus(503);
            return { error: recorded.error };
          }
        }
        const answer = await handle(named);
        if (options.path !== REVOKE_OTHERS || (answer as { ok?: unknown } | undefined)?.ok !== true) return answer;
        // Its AI clients' connections go with all its sessions, as at a reset or a new password; a retry finishes it.
        try {
          await adminforth()
            .resource("admin_users")
            .dataConnector.client.query(SESSION_SQL.revokeConnections, [String(named.body?.userPk ?? adminUser.pk)]);
        } catch (error: unknown) {
          console.error(`sessions door: AI client connections not ended: ${reasonOf(error)}`);
          response.setStatus(503);
          return { error: "The sessions were ended, but not the account's AI client connections. Try again." };
        }
        return answer;
      },
    });
  }) as IHttpServer["endpoint"];
  return door;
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
  plugin.setupEndpoints = (server) => setup(withSessionsDoor(server, adminforth));
  return plugin;
}
