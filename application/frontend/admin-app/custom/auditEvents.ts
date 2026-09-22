export type AuditRow = Record<string, unknown>;
export type AuditFilters = { find: string; who: string; what: string; from: string; to: string };
type Filter = { field?: string; operator: string; value?: unknown; subFilters?: Filter[] };

const ACTION_GROUPS: Record<string, string[]> = {
  payouts: ["withdrawal.%", "admin_console.withdrawals.%"],
  assets: ["chain_asset.%", "admin_console.assets.%", "admin_console.coins.%", "admin_console.sweeps.%"],
  sync: ["chain_sync.%", "scanner.%"],
  wallets: ["deposit_wallet.%", "history.%"],
  accounts: ["role.%", "user.%", "admin_console.admin_roles.%", "admin_console.admin_users.%"],
};
const PEOPLE = ["admin_user", "operator", "user"];

/** Filters run against the complete log, before pagination. Dates use the viewer's zone. */
export function auditFilters(input: AuditFilters): Filter[] {
  const result: Filter[] = [];
  if (input.find.trim()) result.push({ operator: "or", subFilters: ["action", "actor_id", "target_id", "target_type"].map(field => ({ field, operator: "ilike", value: `%${input.find.trim().replace(/[\\%_]/g, "\\$&")}%` })) });
  if (input.who === "people" || input.who === "automation") result.push({ field: "actor_type", operator: input.who === "people" ? "in" : "nin", value: PEOPLE });
  else if (input.who) result.push({ field: "actor_id", operator: "eq", value: input.who });
  const patterns = ACTION_GROUPS[input.what];
  if (patterns) result.push({ operator: "or", subFilters: patterns.map(value => ({ field: "action", operator: "ilike", value })) });
  if (input.from) result.push({ field: "occurred_at", operator: "gte", value: new Date(`${input.from}T00:00:00`).toISOString() });
  if (input.to) {
    const end = new Date(`${input.to}T00:00:00`);
    end.setDate(end.getDate() + 1);
    result.push({ field: "occurred_at", operator: "lt", value: end.toISOString() });
  }
  return result;
}

export function auditSentence(row: AuditRow): string {
  const actor = PEOPLE.includes(String(row.actor_type)) ? "An operator" : row.actor_type === "worker" ? "A worker" : "Automation";
  const action = String(row.action ?? "");
  const verbs: Record<string, string> = {
    "withdrawal.submit": "submitted a payout", "admin_console.withdrawals.create": "requested a payout",
    "withdrawal.canonical_reorg_detected": "opened a reorg case", "withdrawal.reorg_detected": "opened a reorg case",
    "withdrawal.canonical_reorg_resolved": "resolved a reorg case", "withdrawal.reorg_resolved": "resolved a reorg case",
    "withdrawal.attempts_exhausted": "recorded exhausted payout attempts", "chain_sync.halt": "halted chain scanning",
    "chain_asset.admit": "admitted an asset", "chain_asset.enable": "enabled an asset", "chain_asset.disable": "disabled an asset",
    "chain_asset.sweep_gate": "changed an asset’s sweep gate", "chain_asset.sweep_policy": "set an asset’s sweep policy",
    "chain_asset.sweep_policy_removed": "removed an asset’s sweep policy", "chain_asset.xrpl_issuer.approve": "approved an XRPL issuer",
    "admin_console.assets.admit": "requested asset admission", "admin_console.assets.enable": "requested asset activation",
    "admin_console.sweeps.run": "requested a sweep", "admin_console.sweeps.gate": "requested a sweep gate change",
    "admin_console.sweeps.policy": "requested a sweep policy change",
    "admin_console.coins.create": "requested coin creation",
    "history.resume": "resumed the history walk", "deposit_wallet.create": "created a deposit wallet",
    "role.update": "changed a role", "admin_console.admin_roles.edit": "requested a role change",
    "user.create": "created an account", "admin_console.admin_users.create": "requested account creation",
    "admin_console.admin_users.edit": "requested an account change", "admin_console.admin_roles.create": "requested role creation",
    "admin_console.admin_users.delete": "requested account deletion", "admin_console.admin_roles.delete": "requested role deletion",
  };
  return verbs[action] ? `${actor} ${verbs[action]}.` : `${actor} recorded “${action || "an event"}”.`;
}

export function auditDay(value: unknown, now = new Date()): string {
  const at = new Date(String(value));
  if (Number.isNaN(at.getTime())) return "Date unavailable";
  const yesterday = new Date(now);
  yesterday.setDate(yesterday.getDate() - 1);
  const prefix = at.toDateString() === now.toDateString() ? "Today — " : at.toDateString() === yesterday.toDateString() ? "Yesterday — " : "";
  return prefix + at.toLocaleDateString("en-GB", { day: "2-digit", month: "short", year: "numeric" });
}
