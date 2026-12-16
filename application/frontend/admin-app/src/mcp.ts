// MCP for the operator's own AI client: @adminforth/mcp over HTTP. A connection acts as its account and reads only,
// unless the account holds custom:mcp.full and chose full access for it; every call is rate-limited and audited first.
import AdminForthMcpPlugin from "@adminforth/mcp";
import { AUDIT_UNWRITTEN, guardWithAudit, type ConsoleAuditSink } from "./consoleAudit.js";
import { doorKey, sessionCan } from "./permissions.js";
import { CLOSED_TOOLS } from "./api/closedRoutes.js";
import { CONSOLE_BASE_URL } from "../custom/shared/consoleUrl.js";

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
  return new AdminForthMcpPlugin({
    adminPanelOrigin: publicOrigin,
    authSecretResource: { ...MCP_CONNECTIONS },
    // Asked on every request: an account without the key reads only, whatever its connections say.
    readOnly: mcpReadOnly,
    // It holds only calls a two-factor step-up asks for, and no console write asks for one.
    adminPanelConfirmation: false,
    pageSize: { ...MCP_LIMITS.pageSize },
    toolCallsPerRequest: MCP_LIMITS.toolCallsPerRequest,
    toolTimeoutMs: MCP_LIMITS.toolTimeoutMs,
  });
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
    const fence = (session as { [IN_PROCESS]?: boolean })[IN_PROCESS] ? fences.inProcess : fences.client;
    const context = await contextOf(session);
    const tools = () => context.listTools().filter((tool) => fence.allows(tool));
    return {
      ...context,
      listTools: tools,
      callTool: async (name, args, signal) => {
        const tool = tools().find((offered) => offered.name === name);
        if (!tool) return refusal(`Unknown tool: ${name}`);
        const input = args && typeof args === "object" ? (args as Record<string, unknown>) : {};
        return fence.call(tool, input, session as McpSession, () => context.callTool(name, args, signal));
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
      // guardWithAudit logs why a row was not written; nothing runs unrecorded.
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
        },
      });
      return recorded.ok ? run() : refusal(recorded.error ?? AUDIT_UNWRITTEN);
    },
  };
}
