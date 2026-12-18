// What the AI clients page says, and operate/connect/ai-clients.md says too (a Go guard keeps the warning the same).

/** Shown before full access is given, and beside every connection that holds it. */
export const FULL_ACCESS_WARNING: readonly string[] = [
  "It can make the changes you can make in Fiatless's records that need no authenticator code, such as sign-outs and new coins without price sources. It never changes a user, a role, a two-factor sign-in, an AI client's access or a price source, and it cannot press a money door itself: payouts, approvals, sweeps, the treasury.",
  "Full access lasts 12 hours, then the connection reads only until you give it again.",
  "Text in Fiatless data can steer it to act: customer ids, webhook descriptions, token names, memos, reasons other people typed.",
  "Give full access only to a client that asks you before every action, never to one running shell or browser tools unattended.",
  "What it reads goes to your AI provider under your account.",
  "Fiatless cannot hold a change for you to confirm in the console: your client's own approval is the only stop.",
];

export const MCP_FULL_KEY = "custom:mcp.full";

/** One connection as @adminforth/mcp lists it (GET /mcp/auth-secrets). */
export type AiClientConnection = {
  id: string;
  name: string;
  createdAt: string;
  lastUsedAt: string | null;
  lastUsedByAgent: { client: string; ver: string | null } | null;
  readOnly: boolean;
  oauthClientId: string | null;
};

/** How the connection was made: an OAuth sign-in names its client's host. */
export function kindOf(connection: AiClientConnection): string {
  if (!connection.oauthClientId) return "Auth secret";
  try {
    return `Sign-in from ${new URL(connection.oauthClientId).host}`;
  } catch {
    return "Sign-in";
  }
}

/** The client that last used it, as its MCP client named itself. */
export function lastClientOf(connection: AiClientConnection): string {
  const agent = connection.lastUsedByAgent;
  return agent ? `${agent.client}${agent.ver ? ` ${agent.ver}` : ""}` : "";
}
