import { can } from "./can.js";

export type AuditRow = Record<string, unknown>;
// when: "any", "today", "7" or "30" (days back), or "custom" with the from and to days.
export type AuditFilters = { find: string; who: string; what: string; when: string; from: string; to: string };
type Filter = { field?: string; operator: string; value?: unknown; subFilters?: Filter[] };

// Prefixes of the actions the backend and the console actually write; each action is in exactly one group.
export const ACTION_GROUPS: Record<string, { label: string; patterns: string[] }> = {
  payouts: {
    label: "Payouts",
    patterns: [
      "withdrawal.%",
      "admin_console.withdrawals.%",
      "outbound_reconciliation_case.%",
      "admin_console.cases.%",
      "payout_sends.%",
      "admin_console.payouts.%",
      "payout_approval.%",
      "admin_console.payout_approval.%",
    ],
  },
  assets: {
    label: "Assets and sweeps",
    patterns: [
      "chain_asset.%",
      "sweep.%",
      "blockchain.sweep_switch",
      "blockchain.sweep_interval",
      "coin.%",
      "admin_console.assets.%",
      "admin_console.coins.%",
      "admin_console.sweeps.%",
    ],
  },
  networks: {
    label: "Networks and sync",
    patterns: [
      "chain_sync_checkpoint.%",
      "admin_console.scanners.%",
      "chain_signer_binding.%",
      "deposit_index.%",
      "admin_console.deposit_index.%",
      "history.%",
      "admin_console.history.%",
      "ledger.%",
      "confirmation_policy.%",
      "blockchain.stage",
      "admin_console.blockchains.%",
      "admin_console.confirmation_policy.%",
      "admin_console.lane_items.%",
      "fee_policy.%",
      "admin_console.fee_policy.%",
      "api.%",
    ],
  },
  prices: { label: "Prices", patterns: ["rate_source.%", "admin_console.rate_sources.%"] },
  accounts: {
    label: "Users and roles",
    patterns: ["admin_console.admin_roles.%", "admin_console.admin_users.%"],
  },
  clients: { label: "AI clients", patterns: ["admin_console.mcp.%", "admin_console.mcp_connections.%"] },
  treasury: {
    label: "Treasury",
    patterns: ["treasury.%", "recovery.%", "admin_console.treasury_incidents.%", "admin_console.treasury.%"],
  },
  deposits: {
    label: "Deposits",
    patterns: ["deposit_gap.%", "held_payment.%", "admin_console.held_payments.%", "admin_console.deposit_gaps.%"],
  },
  webhooks: {
    label: "Webhooks",
    patterns: [
      "webhook_endpoint.%",
      "webhook_delivery.%",
      "webhook_private_addresses.%",
      "admin_console.webhook_endpoint.%",
      "admin_console.webhook_delivery.%",
      "admin_console.webhook_private_addresses.%",
    ],
  },
};
const PEOPLE = ["admin_user", "operator", "user"];
// The console's own automatic writers (seedRoles.ts, twoFactor.ts, loginLimit.ts, mcp.ts): their rows carry a people
// actor type.
export const CONSOLE_ACTORS = ["console-startup", "console-code-limit", "console-login-limit", "console-mcp-expiry"];

// Rolling windows, except Today, which starts at the viewer's midnight.
const DAYS_BACK: Record<string, number> = { "7": 7, "30": 30 };

const localDay = (day: string): Date | null => {
  const at = new Date(`${day}T00:00:00`);
  return /^\d{4}-\d{2}-\d{2}$/.test(day) && !Number.isNaN(at.getTime()) ? at : null;
};

/** Filters run against the complete log, before pagination. Days use the viewer's zone. */
export function auditFilters(input: AuditFilters, now = new Date()): Filter[] {
  const result: Filter[] = [];
  if (input.find.trim())
    result.push({
      operator: "or",
      subFilters: ["action", "actor_id", "target_id", "target_type"].map((field) => ({
        field,
        operator: "ilike",
        value: `%${input.find.trim().replace(/[\\%_]/g, "\\$&")}%`,
      })),
    });
  if (input.who === "people") {
    result.push({
      operator: "and",
      subFilters: [
        { field: "actor_type", operator: "in", value: PEOPLE },
        { field: "actor_id", operator: "nin", value: CONSOLE_ACTORS },
      ],
    });
  } else if (input.who === "automation") {
    result.push({
      operator: "or",
      subFilters: [
        { field: "actor_type", operator: "nin", value: PEOPLE },
        { field: "actor_id", operator: "in", value: CONSOLE_ACTORS },
      ],
    });
  } else if (input.who) result.push({ field: "actor_id", operator: "eq", value: input.who });
  const patterns = ACTION_GROUPS[input.what]?.patterns;
  if (patterns)
    result.push({
      operator: "or",
      subFilters: patterns.map((value) => ({ field: "action", operator: "ilike", value })),
    });
  if (input.when === "today") {
    const midnight = new Date(now);
    midnight.setHours(0, 0, 0, 0);
    result.push({ field: "occurred_at", operator: "gte", value: midnight.toISOString() });
  } else if (DAYS_BACK[input.when]) {
    result.push({
      field: "occurred_at",
      operator: "gte",
      value: new Date(now.getTime() - DAYS_BACK[input.when] * 864e5).toISOString(),
    });
  } else if (input.when === "custom") {
    const from = localDay(input.from);
    const to = localDay(input.to);
    if (from) result.push({ field: "occurred_at", operator: "gte", value: from.toISOString() });
    if (to) {
      to.setDate(to.getDate() + 1);
      result.push({ field: "occurred_at", operator: "lt", value: to.toISOString() });
    }
  }
  return result;
}

// What each recorded action did, as the list names it.
const LABELS: Record<string, string> = {
  "admin_console.withdrawals.create": "Requested a payout",
  "admin_console.withdrawals.paid_by": "Asked to confirm a payout",
  "admin_console.withdrawals.fail": "Asked to fail a payout",
  "admin_console.withdrawals.fill_nonce_gap": "Asked to fill a nonce",
  "admin_console.withdrawals.fail_consumed_nonce": "Asked to fail a payout",
  "admin_console.withdrawals.approve": "Asked to approve a payout",
  "admin_console.withdrawals.reject": "Asked to reject a payout",
  "withdrawal.approved": "Approved a payout",
  "withdrawal.rejected": "Rejected a payout",
  "withdrawal.failed": "Failed a payout",
  "withdrawal.failed_by_operator": "Failed a payout",
  "withdrawal.failed_on_consumed_nonce": "Failed a payout",
  "withdrawal.failed_on_coins_spent_elsewhere": "Failed a payout",
  "withdrawal.failed_after_reorg": "Failed a payout",
  "withdrawal.attempts_exhausted": "Ran out of payout attempts",
  "withdrawal.canonical_reorg_detected": "Opened a reorg case",
  "withdrawal.canonical_reorg_resolved": "Resolved a reorg case",
  "withdrawal.canonical_reorg_superseded": "Superseded a reorg case",
  "withdrawal.canonical_reorg_settlement_restored": "Restored a payout's settlement",
  "withdrawal.settlement_ruled": "Ruled a payout's settlement",
  "outbound_reconciliation_case.cancelled": "Closed a payout case",
  "withdrawal.confirmed_on_the_transaction_that_paid_it": "Confirmed a payout",
  "withdrawal.nonce_gap_fill_requested": "Requested a nonce fill",
  "withdrawal.recovery_matched": "Matched a payout in recovery",
  "withdrawal.sent_to_approval": "Sent a payout to approval",
  "withdrawal.repeated_payout_released": "Released a repeated payout",
  "payout_sends.held": "Held payout sends",
  "payout_sends.released": "Released payout sends",
  "admin_console.payouts.hold": "Asked to hold or release payout sends",
  "admin_console.payouts.release_repeated": "Asked to release a repeated payout",
  "admin_console.cases.resolve": "Asked to resolve a payout case",
  "admin_console.payout_approval.configure": "Changed payout approval",
  "payout_approval.configured": "Changed payout approval",
  "admin_console.sweeps.run": "Requested a sweep",
  "admin_console.sweeps.policy": "Changed a sweep policy",
  "admin_console.sweeps.switch": "Switched auto sweep",
  "blockchain.sweep_switch": "Switched auto sweep",
  "admin_console.sweeps.interval": "Set the auto sweep interval",
  "blockchain.sweep_interval": "Set the auto sweep interval",
  "chain_asset.sweep_policy": "Set a sweep policy",
  "chain_asset.sweep_policy_removed": "Removed a sweep policy",
  "sweep.canonical_reorg_detected": "Detected a reorged sweep",
  "sweep.reorg_detected": "Detected a reorged sweep",
  "sweep.canonical_reorg_timed_out": "Escalated a reorged sweep",
  "sweep.reorg_operator_attention": "Escalated a reorged sweep",
  "sweep.reorg_resolved": "Resolved a reorged sweep",
  "sweep.canonical_reorg_superseded": "Superseded a reorged sweep",
  "admin_console.assets.admit": "Listed a token",
  "admin_console.assets.enable": "Enabled an asset",
  "chain_asset.admit": "Admitted an asset",
  "chain_asset.enable": "Enabled an asset",
  "admin_console.assets.capability": "Asked to switch an asset's deposits or payouts",
  "chain_asset.capability": "Switched an asset's deposits or payouts",
  "admin_console.coins.create": "Created a coin",
  "coin.create": "Created a coin",
  "admin_console.coins.price_sources": "Changed price sources",
  "coin.rate_sources": "Changed price sources",
  "admin_console.blockchains.configure": "Changed a network",
  "admin_console.blockchains.check_plan": "Asked to check a node plan",
  "blockchain.stage": "Staged a network",
  "admin_console.confirmation_policy.configure": "Changed confirmations",
  "confirmation_policy.configure": "Changed confirmations",
  "admin_console.fee_policy.configure": "Changed fee limits",
  "fee_policy.configure": "Changed fee limits",
  "api.recompose_restart": "Restarted to start a chain",
  "chain_sync_checkpoint.clear_halt": "Cleared a scanner halt",
  "admin_console.scanners.clear_halt": "Asked to clear a scanner halt",
  "chain_sync_checkpoint.skip_unreadable": "Skipped a transaction",
  "admin_console.scanners.skip_unreadable": "Asked to skip a transaction",
  "chain_sync_checkpoint.reanchor": "Re-anchored a scanner",
  "chain_sync_checkpoint.pass_untraceable": "Passed an untraceable block",
  "chain_signer_binding.bind": "Bound a treasury",
  "chain_signer_binding.start_over": "Started a network over",
  "admin_console.treasury.start_over": "Started a network over",
  "deposit_index.recovery_floor": "Raised the deposit index",
  "deposit_index.raise": "Raised the deposit index",
  "admin_console.deposit_index.raise": "Asked to raise the deposit index",
  "history.resume": "Resumed the history walk",
  "admin_console.history.resume": "Asked to retry a history",
  "ledger.chain_effects.reversed": "Reversed ledger effects",
  "ledger.chain_effects.reapplied": "Reapplied ledger effects",
  "ledger.adjustment": "Adjusted the ledger",
  "admin_console.lane_items.return": "Returned a set-aside item",
  "admin_console.rate_sources.configure": "Switched a price source",
  "rate_source.configure": "Switched a price source",
  "rate_source.recover": "Returned a price source",
  "admin_console.admin_users.create": "Invited a user",
  "admin_console.admin_users.edit": "Changed a user",
  "admin_console.admin_users.delete": "Deleted a user",
  "admin_console.admin_users.twofa_reset": "Reset 2FA",
  "admin_console.admin_users.twofa_locked": "Locked sign-in",
  "admin_console.admin_users.login_throttled": "Held back sign-ins",
  "admin_console.admin_users.twofa_enrolled": "Set up 2FA",
  "admin_console.admin_users.sign_in": "Signed in",
  "admin_console.admin_users.bootstrap_created": "Created the first account",
  "admin_console.admin_users.revoke_session": "Ended a session",
  "admin_console.admin_users.revoke_other_sessions": "Ended sessions",
  "admin_console.admin_users.first_password_set": "Replaced the first password",
  "admin_console.admin_roles.create": "Created a role",
  "admin_console.admin_roles.edit": "Changed a role",
  "admin_console.admin_roles.delete": "Deleted a role",
  "admin_console.admin_roles.seed": "Seeded a role",
  "admin_console.treasury_incidents.acknowledge": "Acknowledged an incident",
  "admin_console.treasury.count": "Requested a treasury count",
  "admin_console.treasury.receive": "Viewed a treasury address",
  "treasury.count": "Counted treasury money",
  "treasury.recovery_outflow_recorded": "Recorded a recovery outflow",
  "recovery.opened": "Opened a recovery",
  "recovery.accepted": "Accepted a recovery",
  "recovery.superseded": "Closed a recovery for a new one",
  "admin_console.deposit_gaps.credit": "Requested a gap credit",
  "admin_console.deposit_gaps.reverse_credit": "Asked to take back a gap credit",
  "deposit_gap.credit": "Credited a deposit gap",
  "deposit_gap.credit_reversed": "Reversed a gap credit",
  "deposit_gap.superseded": "Superseded a gap credit",
  "admin_console.held_payments.release": "Asked to release a held payment",
  "admin_console.held_payments.send": "Asked to send a held payment",
  "held_payment.release": "Released a held payment",
  "held_payment.send": "Named an address for a held payment",
  "held_payment.approve": "Approved a held payment's send",
  "admin_console.assistant.ask": "Asked the assistant",
  "admin_console.assistant.read": "Read data through the assistant",
  "admin_console.mcp.read": "Read data through an AI client",
  "admin_console.mcp.write": "Changed data through an AI client",
  "admin_console.mcp_connections.create": "Connected an AI client",
  "admin_console.mcp_connections.access": "Changed an AI client's access",
  "admin_console.mcp_connections.revoke": "Revoked an AI client",
  "admin_console.mcp_connections.access_expired": "Ended an AI client's full access",
  "admin_console.mcp_connections.expired": "Removed an expired AI client",
  "webhook_endpoint.register": "Registered a webhook",
  "webhook_endpoint.disable": "Disabled a webhook",
  "webhook_endpoint.rotate_secret": "Rotated a webhook secret",
  "webhook_endpoint.update": "Changed a webhook",
  "webhook_endpoint.test": "Sent a webhook test event",
  "admin_console.webhook_endpoint.register": "Added a webhook",
  "admin_console.webhook_endpoint.update": "Changed a webhook",
  "admin_console.webhook_endpoint.rotate_secret": "Rotated a webhook secret",
  "admin_console.webhook_endpoint.disable": "Disabled a webhook",
  "admin_console.webhook_delivery.replay": "Sent a webhook again",
  "webhook_delivery.replay": "Sent a webhook again",
  "admin_console.webhook_private_addresses.configure": "Set webhook private addresses",
  "webhook_private_addresses.configure": "Set webhook private addresses",
};
// Families whose last word varies (an outcome, a capability, a decision).
const LABEL_PREFIXES: [string, string][] = [
  ["outbound_reconciliation_case.", "Resolved a payout case"],
  ["chain_asset.enable_", "Enabled an asset"],
];

/** The list's short past-tense action. Unmapped actions never reach prose; the code stays in Details. */
export function actionLabel(action: unknown): string {
  const code = String(action ?? "");
  return LABELS[code] ?? LABEL_PREFIXES.find(([prefix]) => code.startsWith(prefix))?.[1] ?? "Recorded an event";
}

// Only an exception carries an icon and a colour.
const TONES: Record<string, "warn" | "bad" | "good"> = {
  "admin_console.admin_users.twofa_locked": "warn",
  "admin_console.admin_users.login_throttled": "warn",
  "sweep.canonical_reorg_timed_out": "warn",
  "sweep.reorg_operator_attention": "warn",
  "withdrawal.canonical_reorg_detected": "bad",
  "sweep.canonical_reorg_detected": "bad",
  "sweep.reorg_detected": "bad",
  "withdrawal.attempts_exhausted": "bad",
  "withdrawal.canonical_reorg_resolved": "good",
  "sweep.reorg_resolved": "good",
};
export function actionTone(action: unknown): "warn" | "bad" | "good" | "" {
  return TONES[String(action ?? "")] ?? "";
}

// Picks "Withheld" only; the server withholds the same columns. Changes needs both state keys, metadata its own, all the show key.
export function payloadAccess(viewer: unknown): { changes: boolean; metadata: boolean } {
  const show = can(viewer, "audit_events:show");
  return {
    changes: show && can(viewer, "field:audit_events.before_state") && can(viewer, "field:audit_events.after_state"),
    metadata: show && can(viewer, "field:audit_events.metadata"),
  };
}

const isPerson = (row: AuditRow) =>
  PEOPLE.includes(String(row.actor_type)) && !CONSOLE_ACTORS.includes(String(row.actor_id));

/** Who acted: a person by what the row recorded (their email), the console's own writers and the workers by kind. */
export function whoOf(row: AuditRow): { name: string; person: boolean } {
  if (isPerson(row)) return { name: String(row.actor_id || "—"), person: true };
  if (CONSOLE_ACTORS.includes(String(row.actor_id))) return { name: "Console", person: false };
  return { name: row.actor_type === "worker" ? "Worker" : "System", person: false };
}

// Unmapped actions never reach prose; the raw code stays on the record page.
export function auditSentence(row: AuditRow): string {
  const action = String(row.action ?? "");
  // Only the console's own startup writes this one.
  if (action === "admin_console.admin_roles.seed") return "The console seeded a role’s starting permissions.";
  // And only its code limit this one.
  if (action === "admin_console.admin_users.twofa_locked")
    return "The console locked an account’s sign-in after too many refused codes.";
  if (action === "admin_console.admin_users.login_throttled")
    return "The console held back sign-ins after too many wrong passwords.";
  const actor = isPerson(row) ? "An operator" : row.actor_type === "worker" ? "A worker" : "Automation";
  const label = actionLabel(action);
  return `${actor} ${label[0].toLowerCase()}${label.slice(1)}.`;
}

const KINDS: Record<string, string> = {
  withdrawal: "Payout",
  blockchain: "Network",
  admin_user: "User",
  user: "User",
  admin_role: "Role",
  role: "Role",
  chain_asset: "Asset",
  coin: "Coin",
  chain_transaction: "Transaction",
  deposit_gap_incident: "Deposit gap",
  treasury_incident: "Incident",
  outbound_reconciliation_case: "Payout case",
  chain_sync_checkpoint: "Scanner",
  rate_source: "Price source",
  ledger_account: "Ledger account",
  payout_sends: "Payouts",
  lane_item_quarantine: "Set-aside item",
  webhook_endpoint: "Webhook",
  webhook_delivery: "Webhook delivery",
  webhook_private_addresses: "Private addresses",
  payment_hold: "Held payment",
  assistant_session: "Assistant session",
  recovery_hold: "Recovery",
};
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** names holds what the viewer may read, keyed "<target type>:<target id>"; anything else is a short id. */
export function subjectOf(row: AuditRow, names: ReadonlyMap<string, string>): string {
  const type = String(row.target_type ?? "");
  const id = String(row.target_id ?? "");
  if (!type && !id) return "—";
  const kind = KINDS[type] ?? (type ? type[0].toUpperCase() + type.slice(1).replaceAll("_", " ") : "Record");
  return `${kind} ${names.get(`${type}:${id}`) ?? (UUID.test(id) ? id.slice(0, 8) : id)}`.trim();
}

const fieldName = (key: string) => (key[0]?.toUpperCase() ?? "") + key.slice(1).replaceAll("_", " ");
const shown = (value: unknown) =>
  value === undefined || value === null ? "—" : typeof value === "object" ? JSON.stringify(value) : String(value);
const record = (value: unknown): Record<string, unknown> =>
  value && typeof value === "object" && !Array.isArray(value) ? (value as Record<string, unknown>) : {};

type Change = { field: string; before: string; after: string };

// An edit records only what it set, a deletion only what was there; a list reads as its size or, entry by entry, On and Off.
export function changeRows(before: unknown, after: unknown): Change[] {
  const a = record(before),
    b = record(after);
  return Object.keys(Object.keys(b).length ? b : a)
    .sort()
    .filter((key) => JSON.stringify(a[key]) !== JSON.stringify(b[key]))
    .flatMap((key): Change[] => {
      const [was, is] = [a[key], b[key]];
      if (Array.isArray(was) && Array.isArray(is)) {
        const [old, now] = [new Set(was.map(String)), new Set(is.map(String))];
        return [...new Set([...old, ...now])]
          .filter((entry) => old.has(entry) !== now.has(entry))
          .sort()
          .map((entry) => ({
            field: entry,
            before: old.has(entry) ? "On" : "Off",
            after: now.has(entry) ? "On" : "Off",
          }));
      }
      const size = (value: unknown) =>
        Array.isArray(value) ? String(value.length) : value === undefined || value === null ? "None" : shown(value);
      if (Array.isArray(was) || Array.isArray(is))
        return [{ field: fieldName(key), before: size(was), after: size(is) }];
      return [{ field: fieldName(key), before: shown(was), after: shown(is) }];
    });
}

// The export holds at most this many of the newest matching events.
export const EXPORT_LIMIT = 10_000;
export const EXPORT_FIELDS = [
  "occurred_at",
  "actor_type",
  "actor_id",
  "action",
  "target_type",
  "target_id",
  "id",
] as const;

// A spreadsheet runs a cell that starts with one of these as a formula, so it is prefixed with a quote.
const FORMULA = /^[=+\-@\t\r]/;

function cell(value: unknown): string {
  let text = value === undefined || value === null ? "" : String(value);
  if (FORMULA.test(text)) text = `'${text}`;
  return /[",\r\n]/.test(text) ? `"${text.replaceAll('"', '""')}"` : text;
}

/** RFC 4180 rows of the list's own fields, read through the same gated list as the page. */
export function auditCsv(rows: readonly AuditRow[]): string {
  return (
    [EXPORT_FIELDS.join(","), ...rows.map((row) => EXPORT_FIELDS.map((field) => cell(row[field])).join(","))].join(
      "\r\n",
    ) + "\r\n"
  );
}
