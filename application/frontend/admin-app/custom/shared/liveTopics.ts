// Live updates: the server only says "this area changed"; a page refetches through its own gated routes.

export const LIVE_CHANNEL = "console_changes";

export const LIVE_TOPICS = [
  "transactions",
  "payouts",
  "customers",
  "sync",
  "balances",
  "sweeps",
  "cases",
  "audit",
  "prices",
] as const;

export type LiveTopic = (typeof LIVE_TOPICS)[number];

// The tables whose console triggers notify, and the topics each one moves. internal_moves: a withdrawal that is a sweep
// or a gas top-up, which payout pages never hear.
export const TABLE_TOPICS: Readonly<Record<string, readonly LiveTopic[]>> = {
  chain_transactions: ["transactions", "balances"],
  withdrawals: ["payouts", "balances"],
  internal_moves: ["sweeps"],
  withdrawal_reservations: ["balances"],
  ledger_postings: ["balances"],
  treasury_incidents: ["balances"],
  treasury_funding_gates: ["balances"],
  treasury_funding_refusals: ["balances"],
  treasury_custody: ["balances"],
  treasury_counts: ["balances"],
  treasury_payout_headroom: ["payouts", "balances"],
  xrpl_account_reserves: ["balances"],
  deposit_wallets: ["customers"],
  chain_sync_checkpoints: ["sync"],
  node_read_modes: ["sync"],
  wallet_meta: ["sync", "balances"],
  outbound_reconciliation_cases: ["cases", "payouts"],
  outbound_canonical_reorg_cases: ["cases", "payouts"],
  unrequested_arrival_incidents: ["cases"],
  unrequested_arrival_payments: ["cases"],
  deposit_gap_incidents: ["cases"],
  audit_events: ["audit"],
  bitcoin_sweep_runs: ["sweeps"],
  chain_sweep_policies: ["sweeps"],
  chain_sweep_switches: ["sweeps"],
  chain_assets: ["sweeps"],
  market_rate_observations: ["prices"],
  market_rate_provider_polls: ["prices"],
  market_rate_source_states: ["prices"],
};

// Scanners write checkpoints every few seconds and rate pollers every minute; a slower beat keeps pages still.
export const TOPIC_DEBOUNCE_MS: Readonly<Record<LiveTopic, number>> = {
  transactions: 1000,
  payouts: 500,
  customers: 1000,
  sync: 5000,
  balances: 1000,
  sweeps: 1000,
  cases: 500,
  audit: 500,
  prices: 5000,
};

// A viewer may subscribe when it holds any one of these keys: the pages that refetch on the topic need one of them.
export const TOPIC_KEYS: Readonly<Record<LiveTopic, readonly string[]>> = {
  transactions: ["payments:list", "wallet_transactions:list"],
  payouts: ["withdrawals:list"],
  customers: ["deposit_wallets:list"],
  sync: ["custom:balances.read", "blockchains:list"],
  balances: ["custom:balances.read"],
  sweeps: ["blockchains:show"],
  cases: [
    "outbound_reconciliation_cases:list",
    "outbound_canonical_reorg_cases:list",
    "withdrawals:list",
    "deposit_gaps:list",
    "chain_transactions:list",
  ],
  audit: ["audit_events:list"],
  prices: ["custom:reference.read"],
};

// What the sidebar's badges count moves with: menuBadges.test.ts holds every table a badge reads to one of these.
export const BADGE_TOPICS: readonly LiveTopic[] = ["cases", "payouts", "balances", "sync"];

export function liveTopicPath(topic: LiveTopic): string {
  return `/live/${topic}`;
}

export function liveTopicOf(path: string): LiveTopic | null {
  const name = path.startsWith("/live/") ? path.slice("/live/".length) : "";
  return (LIVE_TOPICS as readonly string[]).includes(name) ? (name as LiveTopic) : null;
}

/** The topics a notification from `table` moves; an unknown table moves nothing. */
export function topicsForTable(table: string): readonly LiveTopic[] {
  return Object.hasOwn(TABLE_TOPICS, table) ? TABLE_TOPICS[table] : [];
}
