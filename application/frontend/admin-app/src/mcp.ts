// MCP for the operator's own AI client: @adminforth/mcp over HTTP. A connection acts as its account and reads only,
// unless the account holds custom:mcp.full and chose full access for it; every call is rate-limited and audited first.
import AdminForthMcpPlugin from "@adminforth/mcp";
import { OAuthError } from "@adminforth/mcp/dist/oauth/errors.js";
import { AUDIT_UNWRITTEN, guardWithAudit, type ConsoleAuditSink } from "./consoleAudit.js";
import { doorKey, sessionCan } from "./permissions.js";
import { CLOSED_TOOLS } from "./api/closedRoutes.js";
import { stepUpConsent } from "./stepUp.js";
import { CONSOLE_BASE_URL } from "../custom/shared/consoleUrl.js";
import { STEP_UP_HEADER } from "../custom/shared/stepUp.js";
import { isUuid } from "../custom/shared/withdrawalForm.js";
import { reasonOf } from "./logSafe.js";

export const MCP_FULL_KEY = doorKey("mcp.full");

// The plugin's one endpoint for clients, which authenticates them itself and has no session to show.
export const MCP_ENDPOINT = `${CONSOLE_BASE_URL}/adminapi/v1/mcp`;

// Exact, the query aside: a spelling Express would also route here is refused, never admitted.
export function isMcpRequest(requestUrl: unknown): boolean {
  if (typeof requestUrl !== "string") return false;
  try {
    return new URL(requestUrl, "http://console.invalid").pathname.replace(/\/$/, "") === MCP_ENDPOINT;
  } catch {
    return false;
  }
}

export const MCP_LIMITS = {
  // Rows a read returns by default and at most.
  pageSize: { default: 10, max: 100 },
  // Calls a client is told to make for one request before it asks to go on: advice, not a limit.
  toolCallsPerRequest: 10,
  // A call that runs longer fails; a change it started may still complete.
  toolTimeoutMs: 15_000,
  // Calls one connection may make in a minute, whatever its client was told.
  callsPerMinute: 30,
} as const;

export const MCP_CONNECTIONS = {
  resourceId: "mcp_connections",
  idField: "id",
  nameField: "name",
  secretHashField: "secret_hash",
  userIdField: "user_id",
  createdAtField: "created_at",
  lastUsedAtField: "last_used_at",
  lastUsedByAgentField: "last_used_by_agent",
  readOnlyField: "read_only",
  oauthClientIdField: "oauth_client_id",
} as const;

// In place of the plugin's own page, which it adds only when no page holds its slug.
export const MCP_SETTINGS_PAGE = {
  slug: "mcp",
  pageLabel: "AI clients",
  icon: "lucide:bot",
  component: "@@/components/McpConnections.vue",
  isVisible: () => true,
};

export const mcpReadOnly = ({ adminUser }: { adminUser: unknown }): boolean => !sessionCan(adminUser, MCP_FULL_KEY);

export function mcpPlugin(publicOrigin: string): AdminForthMcpPlugin {
  const plugin = new AdminForthMcpPlugin({
    adminPanelOrigin: publicOrigin,
    authSecretResource: { ...MCP_CONNECTIONS },
    // Asked on every request: an account without the key reads only, whatever its connections say.
    readOnly: mcpReadOnly,
    // It would hold a client's call that asks for a second factor until a person confirms it: such calls are refused.
    adminPanelConfirmation: false,
    pageSize: { ...MCP_LIMITS.pageSize },
    toolCallsPerRequest: MCP_LIMITS.toolCallsPerRequest,
    toolTimeoutMs: MCP_LIMITS.toolTimeoutMs,
  });
  stepUpConsent(plugin as unknown as Parameters<typeof stepUpConsent>[0]);
  return plugin;
}

export type McpTool = { name: string; annotations?: { readOnlyHint?: boolean } };
export type McpToolResult = { output: unknown; isError: boolean };
export type McpSession = {
  adminUser: { pk?: unknown; dbUser?: Record<string, unknown>; permissions?: unknown; executedBy?: unknown };
  connection: { id: string; name: string };
  readOnly: boolean;
};

/** What one connection may list and call, and how an allowed call runs. */
export interface ToolFence {
  allows(tool: McpTool): boolean;
  call(
    tool: McpTool,
    args: Record<string, unknown>,
    session: McpSession,
    run: () => Promise<McpToolResult>,
  ): Promise<McpToolResult>;
}

type Context = {
  listTools(): McpTool[];
  callTool(name: string, args: unknown, signal?: AbortSignal): Promise<McpToolResult>;
};
type Internals = {
  openConnection(session: object): Promise<unknown>;
  sessionContext(session: object): Promise<Context>;
  externalClients?: { oauth?: { serverReadOnly: (adminUser: unknown) => Promise<boolean> } };
};

const IN_PROCESS = Symbol("inProcess");

export const refusal = (error: string): McpToolResult => ({ output: { error }, isError: true });

// Every connection's tools come from sessionContext: in process for the assistant (openConnection), over HTTP for a
// client. Each kind gets its own fence; a name a fence does not allow is unknown to it.
export function fenceMcp(plugin: AdminForthMcpPlugin, fences: { inProcess: ToolFence; client: ToolFence }): void {
  const internals = plugin as unknown as Internals;
  const open = internals.openConnection.bind(plugin);
  internals.openConnection = (session) => open({ ...session, [IN_PROCESS]: true });
  const contextOf = internals.sessionContext.bind(plugin);
  internals.sessionContext = async (session) => {
    const { headers, [IN_PROCESS]: inProcess } = session as { headers: object; [IN_PROCESS]?: boolean };
    const fence = inProcess ? fences.inProcess : fences.client;
    // A client's own code confirms nothing, and a wrong one would count against its account's codes.
    const heard = { ...headers, [STEP_UP_HEADER.toLowerCase()]: undefined };
    const context = await contextOf(inProcess ? session : { ...session, headers: heard });
    const tools = () => context.listTools().filter((tool) => fence.allows(tool));
    return {
      ...context,
      listTools: tools,
      callTool: async (name, args, signal) => {
        const tool = tools().find((offered) => offered.name === name);
        if (!tool) return refusal(`Unknown tool: ${name}`);
        const input = args && typeof args === "object" ? (args as Record<string, unknown>) : {};
        try {
          return await fence.call(tool, input, session as McpSession, () => context.callTool(name, args, signal));
        } catch (error: unknown) {
          // As answerFailures (src/index.ts) for the console's own requests: a driver's text stays in the log.
          console.error(`MCP call of ${name} failed: ${reasonOf(error)}`);
          return refusal("The request failed.");
        }
      },
    };
  };
}

// OAuth sign-ins read only: full access is chosen on the AI clients page, after its warning.
export function readOnlySignIns(plugin: AdminForthMcpPlugin): void {
  const oauth = (plugin as unknown as Internals).externalClients?.oauth;
  if (!oauth || typeof oauth.serverReadOnly !== "function") {
    throw new Error("@adminforth/mcp has no OAuth sign-in to make read-only: check src/mcp.ts against this release");
  }
  oauth.serverReadOnly = async () => true;
}

/** Calls per connection in a sliding minute; a connection's count goes once its minute is empty. */
export class CallRate {
  private readonly calls = new Map<string, number[]>();

  constructor(
    private readonly perMinute: number,
    // Past this many counts, those whose minute is empty go: a connection that stopped calling is not kept forever.
    private readonly tracked = 1000,
  ) {}

  take(connection: string, now: number): boolean {
    const recent = (this.calls.get(connection) ?? []).filter((at) => now - at < 60_000);
    const allowed = recent.length < this.perMinute;
    if (allowed) recent.push(now);
    if (recent.length > 0) this.calls.set(connection, recent);
    else this.calls.delete(connection);
    if (this.calls.size > this.tracked) {
      for (const [id, times] of this.calls) if (now - times[times.length - 1] >= 60_000) this.calls.delete(id);
    }
    return allowed;
  }
}

// The assistant's own tools: they answer only inside an assistant turn.
const ASSISTANT_ONLY = ["assistant_home_overview"];
const SAFE = /^[A-Za-z0-9_.:-]{1,128}$/;
const safe = (value: unknown) =>
  (typeof value === "string" || typeof value === "number") && SAFE.test(String(value)) ? String(value) : null;

// A read is a tool the plugin marks as reading only, or its skill text.
export const writes = (tool: McpTool): boolean =>
  tool.annotations?.readOnlyHint !== true && tool.name !== "fetch_skill";

// Accounts, roles, their second factors (Reset two-factor is an admin_users action) and AI client access change in the
// console only: a client's secret, full access or not, must not make an account or give one a factor or a grant.
export const CONSOLE_ONLY_RESOURCES: readonly string[] = ["admin_users", "admin_roles", "mcp_connections"];
export const CONSOLE_ONLY = "Accounts, roles, two-factor sign-in and AI client access change in the console only.";

// A connection signs in for 30 days from its making; full access lasts 12 hours from its giving, then it reads only.
export const MCP_EXPIRY = { connectionDays: 30, fullAccessHours: 12 } as const;

// The audit rows of an end no person asked for name it, as the console's own writer (custom/shared/auditEvents.ts
// CONSOLE_ACTORS).
export const MCP_EXPIRY_ACTOR = "console-mcp-expiry";

// Full access given over 12 hours ago, by the connection's latest access row, ends: the AI clients page records each
// change there, on the database's clock. $1 names one connection, or null for all; it returns those it ended. Each end
// writes its own row in the same statement, so an expiry is never unrecorded, and never reads as a person's change.
export const MCP_FULL_ACCESS_EXPIRY_SQL = `WITH ended AS (
  UPDATE public.mcp_connections AS connection SET read_only = true
   WHERE NOT connection.read_only AND ($1::uuid IS NULL OR connection.id = $1::uuid) AND NOT EXISTS (
     SELECT FROM (SELECT access.after_state, access.occurred_at FROM public.audit_events AS access
                   WHERE access.target_type = 'mcp_connection' AND access.target_id = connection.id::text
                     AND access.action = 'admin_console.mcp_connections.access'
                   ORDER BY access.occurred_at DESC LIMIT 1) AS latest
      WHERE latest.after_state -> 'read_only' = 'false' AND latest.occurred_at > now() - interval '12 hours')
  RETURNING connection.id, connection.name)
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, before_state, after_state,
                                 metadata)
SELECT gen_random_uuid(), 'admin_user', 'console-mcp-expiry', 'admin_console.mcp_connections.access_expired',
       'mcp_connection', ended.id::text, jsonb_build_object('name', ended.name, 'read_only', false), '{"read_only": true}',
       '{"actor_role": null, "full_access_hours": 12}'
  FROM ended RETURNING target_id`;

// Connections made over 30 days ago no longer sign in; this takes them off the AI clients page, each with its row in
// the same statement.
export const MCP_CONNECTION_EXPIRY_SQL = `WITH gone AS (
  DELETE FROM public.mcp_connections WHERE created_at <= now() - interval '30 days'
  RETURNING id, name, read_only, oauth_client_id)
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, before_state, metadata)
SELECT gen_random_uuid(), 'admin_user', 'console-mcp-expiry', 'admin_console.mcp_connections.expired', 'mcp_connection',
       gone.id::text, jsonb_build_object('name', gone.name, 'read_only', gone.read_only, 'oauth_client_id',
       gone.oauth_client_id), '{"actor_role": null, "connection_days": 30}'
  FROM gone RETURNING target_id`;

// Read after the expiry, not from its RETURNING: a request racing another's expiry of the same connection gets no row.
export const MCP_READ_ONLY_SQL = `SELECT read_only FROM public.mcp_connections WHERE id = $1::uuid`;

type SqlClient = { query(sql: string, values?: unknown[]): Promise<{ rows: Record<string, unknown>[] }> };
type Secret = { id: string; createdAt: unknown; readOnly: boolean };
type Store = { toAuthenticated(secret: Secret): Promise<{ readOnly: boolean } | null> };

// Every sign-in of a client, a secret or an OAuth grant alike, passes here (the plugin's toAuthenticated).
export function expireConnections(plugin: AdminForthMcpPlugin, sql: () => SqlClient): void {
  const store = (plugin as unknown as { externalClients?: { authSecretStore?: Store } }).externalClients
    ?.authSecretStore;
  if (!store || typeof store.toAuthenticated !== "function") {
    throw new Error("@adminforth/mcp has no auth secret store to expire: check src/mcp.ts against this release");
  }
  const toAuthenticated = store.toAuthenticated.bind(store);
  store.toAuthenticated = async (secret) => {
    const age = Date.now() - new Date(secret.createdAt as string).getTime();
    if (!(age < MCP_EXPIRY.connectionDays * 86_400_000)) return null;
    const signedIn = await toAuthenticated(secret);
    if (!signedIn || secret.readOnly) return signedIn;
    await sql().query(MCP_FULL_ACCESS_EXPIRY_SQL, [secret.id]);
    const { rows } = await sql().query(MCP_READ_ONLY_SQL, [secret.id]);
    return rows[0]?.read_only === false ? signedIn : { ...signedIn, readOnly: true };
  };
}

type Change = (id: unknown, ...rest: unknown[]) => Promise<{ error?: string }>;

// An id that is no uuid names no connection. PostgreSQL refuses to read one, which answered 500, not the plugin's 404.
export function connectionsByUuid(plugin: AdminForthMcpPlugin): void {
  const store = (
    plugin as unknown as { externalClients: { authSecretStore: Record<"revoke" | "setReadOnly", Change> } }
  ).externalClients.authSecretStore;
  for (const change of ["revoke", "setReadOnly"] as const) {
    const run = store[change].bind(store);
    store[change] = async (id, ...rest) => (isUuid(id) ? run(id, ...rest) : { error: "MCP auth secret not found" });
  }
}

// An OAuth code already spent, or issued before its account's connections last ended. $1 is its id, the connection's,
// whose create row outlives the connection; $2 its account and $3 its age: End sessions, a two-factor reset and a new
// password each write their row on that account first.
export const MCP_SPENT_CODE_SQL = `SELECT id FROM public.audit_events
 WHERE target_type = 'mcp_connection' AND target_id = $1 AND action = 'admin_console.mcp_connections.create'
UNION ALL
SELECT id FROM public.audit_events
 WHERE target_type = 'admin_user' AND target_id = $2 AND occurred_at >= now() - make_interval(secs => $3)
   AND (action IN ('admin_console.admin_users.revoke_other_sessions', 'admin_console.admin_users.twofa_reset')
        OR metadata -> 'changed_fields' @> '"password"')
 LIMIT 1`;

type Grant = { name: string; readOnly: boolean; oauthClientId: string | null };
type Grants = { findById(id: string): Promise<Grant | null>; deleteById(id: string): Promise<void> };

// A rotated refresh token used again, a sign of theft, ends its connection in the plugin and past the delete hook: its
// row is written here, with the request that sent the token. The connection ends even when the row cannot be written.
export function auditReusedTokens(plugin: AdminForthMcpPlugin, audit: () => ConsoleAuditSink): void {
  const grants = (plugin as unknown as { externalClients?: { authSecretStore?: { repository?: Grants } } })
    .externalClients?.authSecretStore?.repository;
  if (!grants || typeof grants.deleteById !== "function") {
    throw new Error("@adminforth/mcp ends no OAuth connection to record: check src/mcp.ts against this release");
  }
  const end = grants.deleteById.bind(grants);
  grants.deleteById = async (id) => {
    const grant = await grants.findById(id);
    await guardWithAudit(audit(), {
      adminUser: { pk: MCP_EXPIRY_ACTOR },
      action: "mcp_connections.revoke",
      targetType: "mcp_connection",
      targetId: id,
      before: grant && { name: grant.name, read_only: grant.readOnly, oauth_client_id: grant.oauthClientId },
      metadata: { refresh_token_reused: true },
    });
    await end(id);
  };
}

type OAuthCodes = {
  adminforth: { auth: { verify(token: string, type: string, decodeUser: false): Promise<Code | null> } };
  redeemAuthorizationCode(body: { code?: unknown }): Promise<unknown>;
};
type Code = { jti: string; pk: unknown; iat: number };

// The plugin knows a spent code by its connection alone, so a revoke let the same code make that connection again.
export function spendCodesOnce(plugin: AdminForthMcpPlugin, sql: () => SqlClient): void {
  const oauth = (plugin as unknown as { externalClients?: { oauth?: OAuthCodes } }).externalClients?.oauth;
  if (!oauth || typeof oauth.redeemAuthorizationCode !== "function") {
    throw new Error("@adminforth/mcp redeems no OAuth code to check: check src/mcp.ts against this release");
  }
  const redeem = oauth.redeemAuthorizationCode.bind(oauth);
  oauth.redeemAuthorizationCode = async (body) => {
    const code =
      typeof body.code === "string" ? await oauth.adminforth.auth.verify(body.code, "mcp-oauth-code", false) : null;
    if (code) {
      // A second more, for a code approved while an end was under way. An age, so the two clocks are never compared.
      const age = Date.now() / 1000 - code.iat + 1;
      const { rows } = await sql().query(MCP_SPENT_CODE_SQL, [code.jti, String(code.pk), age]);
      if (rows.length > 0) {
        const spent = "Authorization code was already used, or its account's connections were ended";
        throw new OAuthError("invalid_grant", spent);
      }
    }
    return redeem(body);
  };
}

// The AI clients page shows each connection as stored: expired ones are made so every ten minutes.
export function startMcpExpiry(sql: () => SqlClient): void {
  const expire = async () => {
    try {
      await sql().query(MCP_FULL_ACCESS_EXPIRY_SQL, [null]);
      await sql().query(MCP_CONNECTION_EXPIRY_SQL);
    } catch (error: unknown) {
      console.error(`AI client connection expiry failed: ${reasonOf(error)}`);
    }
  };
  void expire();
  setInterval(expire, 10 * 60 * 1000).unref();
}

// A client's connection: the console's tools but those it closes, each call counted, then recorded before it runs.
// Names and ids only: every console user may read the audit log, and a write's values can hold a password.
export function clientFence(audit: () => ConsoleAuditSink, rate = new CallRate(MCP_LIMITS.callsPerMinute)): ToolFence {
  return {
    allows: (tool) => !CLOSED_TOOLS.includes(tool.name) && !ASSISTANT_ONLY.includes(tool.name),
    async call(tool, args, session, run) {
      // Counted before the row: a refused call writes none, so a flood cannot fill the audit log.
      if (!rate.take(session.connection.id, Date.now())) {
        return refusal(`This connection made ${MCP_LIMITS.callsPerMinute} calls in the last minute: wait, then go on.`);
      }
      // The plugin caps a list alone: a dropdown's options are cut to the same page.
      const { max } = MCP_LIMITS.pageSize;
      if (tool.name === "get_resource_foreign_data" && Number(args.limit) > max) args.limit = max;
      const consoleOnly = writes(tool) && CONSOLE_ONLY_RESOURCES.includes(String(args.resourceId));
      // guardWithAudit logs why a row was not written; nothing runs unrecorded, and a refused write is kept too.
      const recorded = await guardWithAudit(audit(), {
        adminUser: session.adminUser as never,
        action: writes(tool) ? "mcp.write" : "mcp.read",
        targetType: "mcp_connection",
        targetId: session.connection.id,
        metadata: {
          tool: tool.name,
          connection: session.connection.name,
          executed_by: typeof session.adminUser.executedBy === "string" ? session.adminUser.executedBy : null,
          access: session.readOnly || mcpReadOnly(session) ? "read_only" : "full",
          resource_id: safe(args.resourceId),
          record_id: safe(args.recordId ?? args.primaryKey),
          action_id: safe(args.actionId),
          record_count: Array.isArray(args.recordIds) ? args.recordIds.length : null,
          ...(consoleOnly ? { refused: true } : {}),
        },
      });
      if (!recorded.ok) return refusal(recorded.error ?? AUDIT_UNWRITTEN);
      if (consoleOnly) return refusal(CONSOLE_ONLY);
      const result = await run();
      // A coin its hook made through the api comes back as AdminForth's "aborted by hook", which a client may retry.
      const made = (result.output as { redirectToRecordId?: unknown } | null)?.redirectToRecordId;
      return made ? { output: { ok: true, newRecordId: made }, isError: false } : result;
    },
  };
}
