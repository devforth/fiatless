// The Cases page's rows: what each case is called, its status word, its facts, and the one action this viewer may take.
import { foreignKeyOf, shortAddress } from "../shared/addressDisplay.js";
import { can, canAny } from "../shared/can.js";
import { CASE_TABS, CLOSED_GAP_STATUSES, type CaseTab } from "../shared/caseKinds.js";
import { networkTitle } from "../shared/chainHue.js";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl.js";
import { RESOLVE_CASE_DOOR } from "../shared/consoleDoors.js";
import { CONSUMED_NONCE_DOOR, offersConsumedNonceExit } from "../shared/consumedNonce.js";
import { offersDepositGapCredit } from "../shared/depositGapCredit.js";
import { formatAssetAmount } from "../shared/exactDecimal.js";
import { agoText } from "../shared/homeBalances.js";
import { PAYMENT_ARRIVALS_DOOR } from "../shared/paymentArrivals.js";
import { RUNBOOK_SECTIONS, runbookLink, type RunbookCase } from "../shared/runbooks.js";
import { ACKNOWLEDGE_KEY, incidentLine, type Incident } from "./treasuryIncidents.js";
import type { Shortfall } from "../shared/treasuryReceive.js";

type Row = Record<string, unknown>;

// permissions.ts DOOR_GATED_PAGES["/cases"] (a test keeps them equal): the custom bundle cannot import from above it.
export const CASES_PAGE_KEYS = [
  "outbound_reconciliation_cases:list",
  "outbound_canonical_reorg_cases:list",
  "deposit_gaps:list",
] as const;

// The keys each tab's reads need, any one of them.
const TAB_READS: Record<CaseTab, readonly string[]> = {
  outgoing: ["outbound_reconciliation_cases:list", "outbound_canonical_reorg_cases:list"],
  treasury: ["custom:balances.read"],
  gaps: ["deposit_gaps:list"],
  arrivals: ["chain_transactions:list"],
};

export function caseTabsFor(adminUser: unknown) {
  if (!canAny(adminUser, CASES_PAGE_KEYS)) return [];
  return CASE_TABS.filter((tab) => canAny(adminUser, TAB_READS[tab.id]));
}

export const OPEN_STATUSES = {
  outbound_reconciliation_cases: ["pending", "running", "retry", "operator_attention"],
  outbound_canonical_reorg_cases: ["open", "reappeared"],
  deposit_gaps: ["open"],
} as const satisfies Record<string, readonly string[]>;

export const CLOSED_STATUSES = {
  outbound_reconciliation_cases: ["resolved", "cancelled"],
  outbound_canonical_reorg_cases: ["resolved"],
  deposit_gaps: CLOSED_GAP_STATUSES,
} as const satisfies Record<keyof typeof OPEN_STATUSES, readonly string[]>;

// What the first column and the two that vary are called in each tab.
export const CASE_HEADS: Record<CaseTab, readonly [string, string, string, string]> = {
  outgoing: ["Payout", "Status", "Amount", "Opened"],
  treasury: ["Incident", "Status", "Amount", "Detected"],
  gaps: ["Customer", "Kind", "Gap", "Detected"],
  arrivals: ["Arrival", "Status", "Amount", "Seen"],
};

export type CaseNetwork = { name: string; chain: string };
export type CaseShow = "open" | "closed" | "all";
export type CaseDoor = "fail" | "ack" | "credit" | "decide" | "resolve";
export type CaseFact = { k: string; v: string; copy?: string; wide?: boolean; muted?: boolean };
export type CaseRow = {
  key: string;
  tab: CaseTab;
  title: string;
  networkId: string;
  network: string;
  chain: string;
  word: string;
  tone: "good" | "warn" | "bad" | "ok";
  icon: "check" | "warning" | "clock" | "cross" | "failed" | "idle";
  amount: string;
  at: string | null;
  closed: boolean;
  action: { door: CaseDoor } | { door: "topup"; href: string } | null;
  facts: CaseFact[];
  link: { text: string; href: string } | null;
  ask: boolean;
  /** A case of a sweep or a gas top-up is a withdrawal's like a payout's: its kind, beside its title. */
  tag: string | null;
  record: Row;
};

const STATES = {
  needs: ["Needs you", "warn", "warning"],
  checking: ["Checking", "ok", "clock"],
  resolved: ["Resolved", "good", "check"],
  failed: ["Failed", "ok", "failed"],
  cancelled: ["Cancelled", "ok", "failed"],
  short: ["Short", "warn", "warning"],
  acknowledged: ["Acknowledged", "ok", "check"],
  more: ["Chain holds more", "warn", "warning"],
  less: ["Ledger counts more", "warn", "warning"],
  twice: ["Counted twice", "warn", "warning"],
  spent: ["Spent outside Fiatless", "warn", "warning"],
  credited: ["Credited", "good", "check"],
  closed: ["Closed", "ok", "check"],
  undecided: ["Undecided", "warn", "warning"],
  accepted: ["Accepted", "good", "check"],
  dismissed: ["Dismissed", "ok", "idle"],
} as const satisfies Record<string, readonly [string, CaseRow["tone"], CaseRow["icon"]]>;
type State = keyof typeof STATES;

const REASONS: Record<string, string> = {
  nonce_consumed_elsewhere: "Another transaction took its nonce",
  reconciliation_nonce_advanced: "Another transaction took its nonce",
  broadcast_outcome_unknown: "Sent, not confirmed yet",
  max_fee_below_base_fee: "No block takes it at its signed fee",
  reconciliation_max_fee_below_base_fee: "No block takes it at its signed fee",
  reconciliation_attempts_exhausted: "Reconciliation ran out of attempts",
  observed_exact_transaction: "Confirmed on chain",
  transaction_observed: "Confirmed on chain",
  // What a person found, as the Resolve dialog records it.
  confirmed_on_chain: "Confirmed on chain",
  not_on_chain: "Will not land",
};

const text = (value: unknown) => (typeof value === "string" && value.trim() !== "" ? value.trim() : null);
// A code nobody has worded yet reads as words, never dropped.
function worded(code: unknown): string {
  const value = text(code);
  if (value === null) return "Not recorded";
  if (Object.hasOwn(REASONS, value)) return REASONS[value];
  const words = value.replaceAll("_", " ");
  return words.charAt(0).toUpperCase() + words.slice(1);
}

// "−0.12 BNB": a sign only when asked for, the true minus sign, and never a rounded-up figure.
function money(amount: unknown, symbol: unknown, sign: "none" | "out" | "signed"): string {
  const shown = formatAssetAmount(amount);
  if (shown.exact === "") return "—";
  const negative = shown.text.startsWith("-");
  const size = `${negative ? shown.text.slice(1) : shown.text}${shown.truncated ? "…" : ""}`;
  const mark = sign === "out" ? "−" : sign === "signed" ? (negative ? "−" : "+") : "";
  return `${mark}${size}${text(symbol) ? ` ${text(symbol)}` : ""}`;
}

const block = (value: unknown) => (text(String(value ?? "")) ? formatAssetAmount(value).text : "Not recorded");
const ago = (at: unknown, now: number) => agoText(text(at), now) || "Not recorded";
const copied = (k: string, value: unknown): CaseFact => {
  const full = text(value);
  return full ? { k, v: shortAddress(full), copy: full } : { k, v: "Not recorded", muted: true };
};
const withheld = (k: string, value: unknown, shown: boolean): CaseFact =>
  shown && text(value) ? { k, v: text(value)! } : { k, v: "Withheld", muted: true };
// docs: the base the server names (runbooks.ts runtimeDocsUrl); absent, the default.
const whatToDo = (kind: RunbookCase, docs?: string) => ({ text: "What to do", href: runbookLink(kind, docs) });

// "Bitcoin (SIGNET)" is the blockchains record label AdminForth puts on a foreign key.
export function networkOf(networks: ReadonlyMap<string, CaseNetwork>, value: unknown): { id: string } & CaseNetwork {
  const id = foreignKeyOf({ value }, "value") ?? "";
  const known = networks.get(id);
  if (known) return { id, ...known };
  const label = text((value as { label?: unknown } | null)?.label) ?? "";
  const [, chain = label, network = ""] = /^(.*) \(([^()]*)\)$/.exec(label) ?? [];
  return { id, name: networkTitle(chain, network) || "Unknown network", chain };
}

function row(
  base: Omit<CaseRow, "word" | "tone" | "icon" | "action" | "link" | "ask" | "tag"> & Partial<CaseRow>,
  state: State,
): CaseRow {
  const [word, tone, icon] = STATES[state];
  return { action: null, link: null, ask: false, tag: null, ...base, word, tone, icon };
}

// The withdrawal kind a case resource annotates (src/resources/withdrawals.ts annotateMoveKinds); a payout's is none.
const MOVE_TAGS: Record<string, string> = { sweep: "Sweep", gas_top_up: "Gas top-up" };

// Reconciliation and reorg cases, newest first, each with its payout's reference and amount when payouts are readable.
export function payoutCaseRows(input: {
  reconciliation: Row[];
  reorg: Row[];
  payouts: ReadonlyMap<string, Row>;
  networks: ReadonlyMap<string, CaseNetwork>;
  viewer: unknown;
  now: number;
  docs?: string;
}): CaseRow[] {
  const common = (record: Row, kind: string, at: unknown) => {
    const payoutId = foreignKeyOf(record, "withdrawal_id") ?? "";
    const payout = input.payouts.get(payoutId);
    const net = networkOf(input.networks, record.blockchain_id);
    const tag = Object.hasOwn(MOVE_TAGS, String(record._move_kind)) ? MOVE_TAGS[String(record._move_kind)] : null;
    return {
      payoutId,
      tag,
      // A sweep's case names its id under its own kind.
      id: copied(`${tag ?? "Payout"} ID`, payoutId),
      base: {
        key: `${kind}:${String(record.id)}`,
        tab: "outgoing" as const,
        record,
        tag,
        title: tag ? payoutId.slice(0, 8) : (text(payout?.external_id) ?? `Payout ${payoutId.slice(0, 8)}`),
        networkId: net.id,
        network: net.name,
        chain: net.chain,
        amount: payout ? money(payout.amount, payout._asset_symbol, "out") : "—",
        at: text(at),
      },
    };
  };
  const rows: CaseRow[] = [];
  for (const record of input.reconciliation) {
    const { payoutId, tag, id, base } = common(record, "reconciliation", record.created_at);
    const status = String(record.status);
    if (status === "resolved" || status === "cancelled") {
      const failed = status === "cancelled" && record.resolution_code === "nonce_consumed_elsewhere";
      rows.push(
        row(
          {
            ...base,
            closed: true,
            facts: [
              { k: "Outcome", v: worded(record.resolution_code), wide: true },
              { k: "Closed", v: ago(record.resolved_at, input.now) },
              id,
            ],
          },
          status === "resolved" ? "resolved" : failed ? "failed" : "cancelled",
        ),
      );
      continue;
    }
    const needs = status === "operator_attention";
    // A nonce another transaction took has one exit, the payout door for its key holder: closing that case would strand
    // the send it holds, a sweep's too. Any other case that needs a person is resolved by its key holder once the chain
    // is checked, and the runbook says how.
    const consumed = needs && offersConsumedNonceExit(record);
    const fails = consumed && !tag && payoutId !== "" && can(input.viewer, CONSUMED_NONCE_DOOR);
    const resolves = needs && !consumed && can(input.viewer, RESOLVE_CASE_DOOR);
    rows.push(
      row(
        {
          ...base,
          closed: false,
          facts: [
            { k: "Reason", v: worded(record.attention_reason_code ?? record.reason_code), wide: true },
            { k: "Last check", v: ago(record.updated_at, input.now) },
            id,
          ],
          action: fails ? { door: "fail" } : resolves ? { door: "resolve" } : null,
          link: needs && !fails ? whatToDo("outbound_reconciliation", input.docs) : null,
        },
        needs ? "needs" : "checking",
      ),
    );
  }
  for (const record of input.reorg) {
    const { id, base } = common(record, "reorg", record.created_at);
    if (String(record.status) === "resolved") {
      rows.push(
        row({ ...base, closed: true, facts: [{ k: "Closed", v: ago(record.resolved_at, input.now) }, id] }, "resolved"),
      );
      continue;
    }
    // The chain decides it, so it is checked; the alert's runbook section says when a person steps in.
    rows.push(
      row(
        {
          ...base,
          closed: false,
          facts: [
            { k: "Reason", v: "Its block left the chain", wide: true },
            { k: "Last check", v: ago(record.updated_at, input.now) },
            id,
          ],
          link: whatToDo("outbound_reorg", input.docs),
        },
        "checking",
      ),
    );
  }
  return newestFirst(rows);
}

type WaitingPayout = {
  id: string;
  chain_asset_id: string;
  status: string;
  external_id?: unknown;
  waiting_since?: unknown;
  chain_name?: unknown;
  network?: unknown;
};

// The treasury cannot fund a queued payout of this asset: Top up, or ask someone who may.
export function shortfallRows(input: {
  shortfalls: Shortfall[];
  payouts: WaitingPayout[];
  networks: ReadonlyMap<string, CaseNetwork>;
  canTopUp: boolean;
  coinOf: (assetId: string) => string | undefined;
  viewer: unknown;
  now: number;
}): CaseRow[] {
  return input.shortfalls.map((item) => {
    const queued = input.payouts
      .filter((payout) => payout.status === "queued" && payout.chain_asset_id === item.asset_id)
      .sort((a, b) => String(a.waiting_since).localeCompare(String(b.waiting_since)));
    const net = input.networks.get(item.network_id) ?? {
      name: networkTitle(queued[0]?.chain_name, queued[0]?.network) || "Unknown network",
      chain: String(queued[0]?.chain_name ?? ""),
    };
    const one = item.queued_count === 1 && queued.length === 1 ? queued[0] : null;
    const coin = input.coinOf(item.asset_id);
    const receive = `${CONSOLE_BASE_URL}/receive?${coin ? `coin=${encodeURIComponent(coin)}&` : ""}network=${encodeURIComponent(item.network_id)}`;
    const openPayout =
      one && can(input.viewer, "withdrawals:show")
        ? { text: "Open payout", href: `${CONSOLE_BASE_URL}/resource/withdrawals/show/${encodeURIComponent(one.id)}` }
        : { text: one ? "Open payout" : "Open payouts", href: `${CONSOLE_BASE_URL}/resource/withdrawals` };
    return row(
      {
        key: `short:${item.network_id}:${item.asset_id}`,
        tab: "treasury",
        record: item as unknown as Row,
        title: "Short for a payout",
        networkId: item.network_id,
        network: net.name,
        chain: net.chain,
        amount: money(item.shortfall, item.symbol, "none"),
        at: text(queued[0]?.waiting_since),
        closed: false,
        facts: [
          one
            ? { k: "Payout", v: text(one.external_id) ?? one.id.slice(0, 8) }
            : { k: "Payouts", v: String(item.queued_count) },
          { k: "Needs", v: money(item.queued, item.symbol, "none") },
          { k: "Ready", v: money(item.payable, item.symbol, "none") },
        ],
        action: input.canTopUp ? { door: "topup", href: receive } : null,
        link: openPayout,
        ask: !input.canTopUp,
      },
      "short",
    );
  });
}

type IncidentRow = Incident & {
  blockchain_id?: string;
  block?: unknown;
  acknowledged_at?: unknown;
  acknowledged_by?: unknown;
  reason?: unknown;
};

// Every incident kind keeps its own sentence (treasuryIncidents.ts); an open one always links its runbook.
export function incidentRows(input: {
  incidents: IncidentRow[];
  networks: ReadonlyMap<string, CaseNetwork>;
  viewer: unknown;
  now: number;
  docs?: string;
}): CaseRow[] {
  return input.incidents.map((incident) => {
    const net = input.networks.get(String(incident.blockchain_id ?? "")) ?? {
      name: networkTitle(incident.chain_name, incident.network) || "Unknown network",
      chain: incident.chain_name ?? "",
    };
    const base = {
      key: `incident:${incident.id}`,
      tab: "treasury" as const,
      record: incident as unknown as Row,
      title: incidentLine(incident).what,
      networkId: String(incident.blockchain_id ?? ""),
      network: net.name,
      chain: net.chain,
      amount: money(incident.amount, incident.symbol, "signed"),
      at: text(incident.detected_at),
    };
    if (text(incident.acknowledged_at)) {
      return row(
        {
          ...base,
          closed: true,
          facts: [
            { k: "Reason", v: text(incident.reason) ?? "Not recorded", wide: true },
            // The route sends the person only to a role that reads the audit trail.
            withheld("By", incident.acknowledged_by, true),
            { k: "Closed", v: ago(incident.acknowledged_at, input.now) },
          ],
        },
        "acknowledged",
      );
    }
    const kind = Object.hasOwn(RUNBOOK_SECTIONS, incident.kind) ? (incident.kind as RunbookCase) : "outside_outflow";
    return row(
      {
        ...base,
        closed: false,
        facts: [copied("Transaction", incident.tx_hash), { k: "Block", v: block(incident.block) }],
        action: can(input.viewer, ACKNOWLEDGE_KEY) ? { door: "ack" } : null,
        link: whatToDo(kind, input.docs),
      },
      "needs",
    );
  });
}

/** What GET /admin/api/deposit-gaps/:id/outflow answers (src/api/depositGaps.ts outflowOf). */
export type GapOutflow = {
  kind: "counted_twice" | "spent_outside" | "ledger_counts_more";
  tx_hash: string | null;
  block?: string | null;
};
const OUTFLOW_STATES: Record<GapOutflow["kind"], State> = {
  counted_twice: "twice",
  spent_outside: "spent",
  ledger_counts_more: "less",
};

// A deposit address read against the ledger. The address only for its field key; the closer only for the audit key.
export function gapRows(input: {
  gaps: Row[];
  outflows: ReadonlyMap<string, GapOutflow | null | undefined>;
  addresses: ReadonlyMap<string, string>;
  networks: ReadonlyMap<string, CaseNetwork>;
  viewer: unknown;
  now: number;
  docs?: string;
}): CaseRow[] {
  return newestFirst(
    input.gaps.map((record) => {
      const net = networkOf(input.networks, record.blockchain_id);
      const base = {
        key: `gap:${String(record.id)}`,
        tab: "gaps" as const,
        record,
        title: text(record.customer) ?? "Customer",
        networkId: net.id,
        network: net.name,
        chain: net.chain,
        amount: money(record.delta, record.symbol, "signed"),
        at: text(record.detected_at),
      };
      const status = String(record.status);
      if (status !== "open") {
        return row(
          {
            ...base,
            closed: true,
            facts: [
              ...(text(record.credit_reason) ? [{ k: "Reason", v: text(record.credit_reason)!, wide: true }] : []),
              // Without the audit key the backend withholds credited_by (actorColumn); a credit always records its reason.
              ...(text(record.credited_by) || text(record.credit_reason)
                ? [withheld("By", record.credited_by, can(input.viewer, "audit_events:list"))]
                : []),
              { k: "Closed", v: ago(record.closed_at, input.now) },
            ],
          },
          status === "credited" ? "credited" : status === "resolved" ? "resolved" : "closed",
        );
      }
      const above = record.kind === "ledger_above_chain";
      const outflow = above ? input.outflows.get(String(record.id)) : undefined;
      const walletId = foreignKeyOf(record, "deposit_wallet_id") ?? "";
      const address = can(input.viewer, "field:deposit_wallets.address")
        ? input.addresses.has(walletId)
          ? [copied("Address", input.addresses.get(walletId))]
          : []
        : [withheld("Address", null, false)];
      // Only a deposit_gap credits (offersDepositGapCredit): the ledger above the chain is an alarm.
      const credits = offersDepositGapCredit(input.viewer, record);
      return row(
        {
          ...base,
          closed: false,
          facts: [
            { k: "On chain", v: money(record.chain_balance, record.symbol, "none") },
            { k: "In the ledger", v: money(record.ledger_balance, record.symbol, "none") },
            { k: "Read at block", v: block(record.position) },
            ...(above ? [copied("Transaction", outflow?.tx_hash)] : []),
            ...address,
          ],
          action: credits ? { door: "credit" } : null,
          link: above
            ? whatToDo(outflow?.kind ?? "ledger_above_chain", input.docs)
            : credits
              ? null
              : whatToDo("deposit_gap", input.docs),
        },
        above ? OUTFLOW_STATES[outflow?.kind ?? "ledger_counts_more"] : "more",
      );
    }),
  );
}

/** A row of GET /admin/api/unrequested-arrivals (src/api/paymentArrivals.ts ARRIVALS_SQL). */
export type ArrivalRow = {
  transaction_id: string;
  tx_hash: string | null;
  blockchain_id: string;
  chain_name: string | null;
  network: string | null;
  chain_asset_id: string;
  symbol: string | null;
  amount: string;
  addresses: number;
  asked_for: string[] | null;
  first_seen: string | null;
  status: string;
  decided_by: string | null;
  reason: string | null;
  closed_at: string | null;
};
const DECIDED: Record<string, State> = { accepted: "accepted", dismissed: "dismissed", resolved: "resolved" };

// One payment's arrivals of one asset, decided at once.
export function arrivalRows(input: { arrivals: ArrivalRow[]; viewer: unknown; now: number; docs?: string }): CaseRow[] {
  return input.arrivals.map((arrival, index) => {
    const base = {
      key: `arrival:${arrival.transaction_id}:${arrival.chain_asset_id}:${arrival.status}:${index}`,
      tab: "arrivals" as const,
      record: arrival as unknown as Row,
      title: `${arrival.addresses} ${arrival.addresses === 1 ? "address" : "addresses"}`,
      networkId: arrival.blockchain_id,
      network: networkTitle(arrival.chain_name, arrival.network) || "Unknown network",
      chain: arrival.chain_name ?? "",
      amount: money(arrival.amount, arrival.symbol, "none"),
      at: text(arrival.first_seen),
    };
    if (arrival.status !== "open") {
      return row(
        {
          ...base,
          closed: true,
          facts: [
            { k: "Reason", v: text(arrival.reason) ?? "Not recorded", wide: true },
            withheld("By", arrival.decided_by, true),
            { k: "Closed", v: ago(arrival.closed_at, input.now) },
          ],
        },
        DECIDED[arrival.status] ?? "closed",
      );
    }
    const decides = can(input.viewer, PAYMENT_ARRIVALS_DOOR);
    return row(
      {
        ...base,
        closed: false,
        facts: [
          copied("Transaction", arrival.tx_hash),
          { k: "Asset", v: text(arrival.symbol) ?? "Not recorded" },
          { k: "Asked for", v: arrival.asked_for?.length ? arrival.asked_for.join(", ") : "—" },
        ],
        action: decides ? { door: "decide" } : null,
        link: decides ? null : whatToDo("unrequested_arrival", input.docs),
      },
      "undecided",
    );
  });
}

function newestFirst(rows: CaseRow[]): CaseRow[] {
  return rows.sort(
    (a, b) => (Date.parse(b.at ?? "") || 0) - (Date.parse(a.at ?? "") || 0) || a.key.localeCompare(b.key),
  );
}

export function openCounts(rows: readonly CaseRow[]): Record<CaseTab, number> {
  const counts = Object.fromEntries(CASE_TABS.map((tab) => [tab.id, 0])) as Record<CaseTab, number>;
  for (const item of rows) if (!item.closed) counts[item.tab] += 1;
  return counts;
}

export function shownRows(rows: readonly CaseRow[], tab: CaseTab, show: CaseShow, networkId: string): CaseRow[] {
  return newestFirst(
    rows.filter(
      (item) =>
        item.tab === tab &&
        (show === "all" || (show === "closed") === item.closed) &&
        (networkId === "" || item.networkId === networkId),
    ),
  );
}
