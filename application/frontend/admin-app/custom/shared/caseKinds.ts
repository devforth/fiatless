// Cases that wait for a person, by kind: where each lists, the statuses that wait, and the key that acts on one.
import { can } from "./can.js";

export type CaseTab = "outgoing" | "treasury" | "gaps" | "arrivals";

export const CASE_TABS: readonly { id: CaseTab; label: string }[] = [
  // Payouts, sweeps and gas top-ups, each tagged: whatever leaves an address of ours (owner 12-02).
  { id: "outgoing", label: "Outgoing" },
  { id: "treasury", label: "Treasury" },
  { id: "gaps", label: "Deposit gaps" },
  { id: "arrivals", label: "Arrivals" },
];

export type CaseKind = {
  id:
    | "payout_nonce"
    | "payout_review"
    | "payout_reorg"
    | "treasury_incident"
    | "deposit_gap"
    | "ledger_above_chain"
    | "arrival";
  tab: CaseTab;
  /** The table it lives in, and the statuses that wait for a person (an incident waits until acknowledged). */
  table: string;
  waiting: readonly string[];
  /** The door that acts on it; null is a runbook-only kind, which no badge counts. */
  door: string | null;
};

export const CASE_KINDS: readonly CaseKind[] = [
  // A payout whose nonce another transaction took: the exit door (consumedNonce.ts offersConsumedNonceExit).
  {
    id: "payout_nonce",
    tab: "outgoing",
    table: "outbound_reconciliation_cases",
    waiting: ["operator_attention"],
    door: "custom:withdrawals.fail_consumed_nonce",
  },
  {
    id: "payout_review",
    tab: "outgoing",
    table: "outbound_reconciliation_cases",
    waiting: ["operator_attention"],
    door: null,
  },
  // A reorged payout waits for the chain, or for a lane's or an operator's proof that its bytes can land no more.
  { id: "payout_reorg", tab: "outgoing", table: "outbound_canonical_reorg_cases", waiting: [], door: null },
  {
    id: "treasury_incident",
    tab: "treasury",
    table: "treasury_incidents",
    waiting: [],
    door: "custom:treasury_incidents.acknowledge",
  },
  { id: "deposit_gap", tab: "gaps", table: "deposit_gaps", waiting: ["open"], door: "custom:deposit_gaps.credit" },
  { id: "ledger_above_chain", tab: "gaps", table: "deposit_gaps", waiting: ["open"], door: null },
  // One payment's undecided arrivals of one asset, decided at once (paymentArrivals.ts PAYMENT_ARRIVALS_DOOR).
  {
    id: "arrival",
    tab: "arrivals",
    table: "unrequested_arrival_incidents",
    waiting: ["open"],
    door: "custom:unrequested_arrivals.decide",
  },
];

// superseded (migration 158) is closed like the other two: never open, never counted.
export const CLOSED_GAP_STATUSES = ["credited", "resolved", "superseded"] as const;

/** The kinds a viewer can act on: the Cases badge counts these and nothing else. */
export function actionableKinds(adminUser: unknown): CaseKind[] {
  return CASE_KINDS.filter((kind) => kind.door !== null && can(adminUser, kind.door));
}

/** The tab a link or a re-pointed old URL names; anything else, an old ?tab=payouts among them, opens Outgoing. */
export function caseTabOf(value: unknown): CaseTab {
  return CASE_TABS.find((tab) => tab.id === value)?.id ?? "outgoing";
}
