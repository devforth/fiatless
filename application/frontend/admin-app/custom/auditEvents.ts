export type AuditRow = Record<string, unknown>;
export type AuditFilters = { find: string; who: string; what: string; from: string; to: string };
type Filter = { field?: string; operator: string; value?: unknown; subFilters?: Filter[] };

// Prefixes of the actions the backend and the console actually write.
export const ACTION_GROUPS: Record<string, { label: string; patterns: string[] }> = {
  payouts: { label: "Payouts", patterns: ["withdrawal.%", "admin_console.withdrawals.%", "outbound_reconciliation_case.%"] },
  assets: { label: "Assets and sweeps", patterns: ["chain_asset.%", "sweep.%", "admin_console.assets.%", "admin_console.coins.%", "admin_console.sweeps.%"] },
  networks: { label: "Networks and sync", patterns: ["chain_sync_checkpoint.%", "history.%", "ledger.%", "admin_console.blockchains.%", "admin_console.confirmation_policy.%"] },
  prices: { label: "Prices", patterns: ["admin_console.rate_sources.%"] },
  accounts: { label: "Users and roles", patterns: ["admin_console.admin_roles.%", "admin_console.admin_users.%"] },
  treasury: { label: "Treasury", patterns: ["admin_console.treasury_incidents.%", "admin_console.treasury.%", "treasury.%"] },
};
const PEOPLE = ["admin_user", "operator", "user"];
// The console's own automatic writers (seedRoles.ts, twoFactor.ts): their rows carry a people actor type.
export const CONSOLE_ACTORS = ["console-startup", "console-code-limit"];

/** Filters run against the complete log, before pagination. Dates use the viewer's zone. */
export function auditFilters(input: AuditFilters): Filter[] {
  const result: Filter[] = [];
  if (input.find.trim()) result.push({ operator: "or", subFilters: ["action", "actor_id", "target_id", "target_type"].map(field => ({ field, operator: "ilike", value: `%${input.find.trim().replace(/[\\%_]/g, "\\$&")}%` })) });
  if (input.who === "people") {
    result.push({ operator: "and", subFilters: [{ field: "actor_type", operator: "in", value: PEOPLE }, { field: "actor_id", operator: "nin", value: CONSOLE_ACTORS }] });
  } else if (input.who === "automation") {
    result.push({ operator: "or", subFilters: [{ field: "actor_type", operator: "nin", value: PEOPLE }, { field: "actor_id", operator: "in", value: CONSOLE_ACTORS }] });
  } else if (input.who) result.push({ field: "actor_id", operator: "eq", value: input.who });
  const patterns = ACTION_GROUPS[input.what]?.patterns;
  if (patterns) result.push({ operator: "or", subFilters: patterns.map(value => ({ field: "action", operator: "ilike", value })) });
  if (input.from) result.push({ field: "occurred_at", operator: "gte", value: new Date(`${input.from}T00:00:00`).toISOString() });
  if (input.to) {
    const end = new Date(`${input.to}T00:00:00`);
    end.setDate(end.getDate() + 1);
    result.push({ field: "occurred_at", operator: "lt", value: end.toISOString() });
  }
  return result;
}

const VERBS: Record<string, string> = {
  "admin_console.treasury_incidents.acknowledge": "acknowledged a treasury incident",
  "admin_console.treasury.count": "requested a treasury count",
  "admin_console.treasury.receive": "viewed a treasury's address to top it up",
  "treasury.count": "counted treasury money",
  "withdrawal.canonical_reorg_detected": "opened a reorg case",
  "withdrawal.canonical_reorg_resolved": "resolved a reorg case",
  "sweep.canonical_reorg_detected": "detected a reorged sweep",
  "sweep.canonical_reorg_timed_out": "escalated a reorged sweep",
  "ledger.chain_effects.reversed": "reversed a transaction’s ledger effects",
  "ledger.chain_effects.reapplied": "reapplied a transaction’s ledger effects",
  "chain_sync_checkpoint.clear_halt": "cleared a scanner halt",
  "chain_asset.admit": "admitted an asset",
  "chain_asset.enable": "enabled an asset",
  "chain_asset.sweep_policy": "set an asset’s sweep policy",
  "chain_asset.sweep_policy_removed": "removed an asset’s sweep policy",
  "chain_asset.xrpl_issuer.approve": "approved an XRPL issuer",
  "history.resume": "resumed the history walk",
  "admin_console.withdrawals.create": "requested a payout",
  "admin_console.withdrawals.fail_consumed_nonce": "asked to fail a payout whose nonce was taken",
  "withdrawal.failed_on_consumed_nonce": "failed a payout whose nonce was taken",
  "admin_console.withdrawals.fail": "asked to fail a payout that could never be paid",
  "withdrawal.failed_by_operator": "failed a payout that could never be paid",
  "admin_console.assets.admit": "requested asset admission",
  "admin_console.assets.enable": "requested asset activation",
  "admin_console.coins.create": "requested coin creation",
  "admin_console.sweeps.run": "requested a sweep",
  "admin_console.sweeps.policy": "requested a sweep policy change",
  "admin_console.blockchains.configure": "requested a network change",
  "admin_console.confirmation_policy.configure": "requested a confirmation policy change",
  "admin_console.rate_sources.configure": "requested a price source change",
  "admin_console.admin_roles.create": "requested role creation",
  "admin_console.admin_roles.edit": "requested a role change",
  "admin_console.admin_roles.delete": "requested role deletion",
  "admin_console.admin_users.create": "requested account creation",
  "admin_console.admin_users.edit": "requested an account change",
  "admin_console.admin_users.delete": "requested account deletion",
};

// Unmapped actions never reach prose; the raw code stays on the record page.
export function auditSentence(row: AuditRow): string {
  const action = String(row.action ?? "");
  // Only the console's own startup writes this one.
  if (action === "admin_console.admin_roles.seed") return "The console seeded a role’s starting permissions.";
  // And only its code limit this one.
  if (action === "admin_console.admin_users.twofa_locked") return "The console locked an account’s sign-in after too many refused codes.";
  const person = PEOPLE.includes(String(row.actor_type)) && !CONSOLE_ACTORS.includes(String(row.actor_id));
  const actor = person ? "An operator" : row.actor_type === "worker" ? "A worker" : "Automation";
  const verb = VERBS[action] ?? (action.startsWith("outbound_reconciliation_case.") ? "resolved a reconciliation case" : "recorded an event");
  return `${actor} ${verb}.`;
}

export function auditDay(value: unknown, now = new Date()): string {
  const at = new Date(String(value));
  if (Number.isNaN(at.getTime())) return "Date unavailable";
  const yesterday = new Date(now);
  yesterday.setDate(yesterday.getDate() - 1);
  const prefix = at.toDateString() === now.toDateString() ? "Today — " : at.toDateString() === yesterday.toDateString() ? "Yesterday — " : "";
  return prefix + at.toLocaleDateString("en-GB", { day: "2-digit", month: "short", year: "numeric" });
}
