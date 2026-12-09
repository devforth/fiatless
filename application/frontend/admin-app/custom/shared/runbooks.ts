// "What to do" for each case, keyed by the kind its row carries: a section of the docs site's alert pages. A Go test
// checks every section is on its page and every treasury incident kind has a line.
// The docs site where docs.yml publishes it, as readModes.ts names it; CONSOLE_DOCS_URL sets another base.
export const DEFAULT_DOCS_URL = "https://devforth.github.io/fiatless";

const ALERT_PAGES_PATH = "/operate/alerts";

export const RUNBOOK_BASE = `${DEFAULT_DOCS_URL}${ALERT_PAGES_PATH}`;

type DocsCarrier = { meta?: { docs?: unknown } | null } | null | undefined;

/** The docs base the server was started with (runtimeAdmission.ts), carried on the login panel's meta as the mode is. */
export function runtimeDocsUrl(
  config?: { loginPageInjections?: { panelHeader?: readonly DocsCarrier[] | null } | null } | null,
): string {
  const docs = config?.loginPageInjections?.panelHeader?.find((injection) => typeof injection?.meta?.docs === "string")
    ?.meta?.docs;
  return typeof docs === "string" && /^https?:\/\/[^\s]+$/.test(docs) ? docs : DEFAULT_DOCS_URL;
}

export const RUNBOOK_SECTIONS = {
  // Payouts: outbound_reconciliation_cases and outbound_canonical_reorg_cases rows.
  outbound_reconciliation: "OutboundReconciliationNeedsAnOperator",
  outbound_reorg: "OutboundReorgCasesOpen",
  // Treasury: treasury_incidents.kind.
  outside_outflow: "TreasuryIncidentsUnacknowledged",
  reserved_input_spent: "TreasuryIncidentsUnacknowledged",
  fee_hold_overrun: "TreasuryIncidentsUnacknowledged",
  transfer_shortfall: "TreasuryIncidentsUnacknowledged",
  rent_hold_overrun: "TreasuryIncidentsUnacknowledged",
  failed_payout_landed: "FailedPayoutLanded",
  // Deposit gaps: deposit_gaps.kind, and a ledger_above_chain gap's outflow kind (src/api/depositGaps.ts).
  deposit_gap: "DepositGapsOpen",
  ledger_above_chain: "LedgerAboveChain",
  counted_twice: "LedgerAboveChain",
  spent_outside: "LedgerAboveChain",
  ledger_counts_more: "LedgerAboveChain",
  // Arrivals. A sweep's case is a withdrawal's: the payout sections above.
  unrequested_arrival: "UnrequestedArrivalsOpen",
  // A customer address Fiatless will not sweep by itself: deposit_wallets.history_sync_failure_code.
  used_before: "UsedBeforeFiatless",
} as const;

export type RunbookCase = keyof typeof RUNBOOK_SECTIONS;

// The alert page that holds each section (docs-site/operate/alerts/<page>.md).
export const RUNBOOK_PAGES: Record<(typeof RUNBOOK_SECTIONS)[RunbookCase], string> = {
  OutboundReconciliationNeedsAnOperator: "payouts",
  OutboundReorgCasesOpen: "payouts",
  TreasuryIncidentsUnacknowledged: "payouts",
  FailedPayoutLanded: "payouts",
  DepositGapsOpen: "deposits",
  LedgerAboveChain: "deposits",
  UnrequestedArrivalsOpen: "deposits",
  UsedBeforeFiatless: "history",
};

// The section's anchor on the site: its heading's {#id}, the heading in lower case.
export const runbookLink = (kind: RunbookCase, docs: string = DEFAULT_DOCS_URL) =>
  `${docs}${ALERT_PAGES_PATH}/${RUNBOOK_PAGES[RUNBOOK_SECTIONS[kind]]}#${RUNBOOK_SECTIONS[kind].toLowerCase()}`;
