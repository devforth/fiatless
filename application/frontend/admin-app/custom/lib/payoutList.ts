// The Payouts list: what it asks AdminForth's list for, and each payout as the S list draws it.
import { shortAddress } from "../shared/addressDisplay.js";
import { networkTitle } from "../shared/chainHue.js";
import { formatConsoleDateTime } from "../shared/consoleDate.js";
import { formatAssetAmount, isPositiveExactDecimal, multiplyExactDecimals } from "../shared/exactDecimal.js";
import { agoText, usdText } from "../shared/homeBalances.js";
import { referenceState, type Rate } from "../shared/rates.js";
import { takesFeePolicy } from "../shared/withdrawalForm.js";
import { attemptsView, payoutMark, withdrawalView, type PayoutMark } from "../shared/withdrawalState.js";

export const PAGE_SIZE = 10;

export const STATUS_TABS = [
  { id: "all", label: "All" },
  { id: "needs_approval", label: "To approve" },
  { id: "queued", label: "Queued" },
  { id: "signing", label: "Signing" },
  { id: "broadcast", label: "Sent" },
  { id: "confirming", label: "Confirming" },
  { id: "confirmed", label: "Confirmed" },
  { id: "failed", label: "Failed" },
] as const;

export type SortField = "external_id" | "blockchain_id" | "destination_address" | "status" | "amount" | "created_at";
export type Sort = { field: SortField; up: boolean };
export const DEFAULT_SORT: Sort = { field: "created_at", up: false };

export type ListQuery = {
  q: string;
  status: string;
  network: string;
  from: string;
  to: string;
  sort: Sort;
  page: number;
};

export type Filter =
  { field: string; operator: "eq" | "ilike" | "gte" | "lt"; value: string } | { operator: "or"; subFilters: Filter[] };

const DESTINATION = "destination_address";

// The connector wraps the value in %…%; escaped, the text is matched as typed.
export const literal = (text: string) => text.replace(/[\\%_]/g, (character) => `\\${character}`);

// A UTC day's start; the end of a range is the next day's start, so the last day counts whole.
export function dayStart(day: string, after = 0): string | null {
  if (!/^\d{4}-\d{2}-\d{2}$/.test(day)) return null;
  const at = new Date(`${day}T00:00:00.000Z`);
  if (Number.isNaN(at.getTime()) || at.toISOString().slice(0, 10) !== day) return null;
  at.setUTCDate(at.getUTCDate() + after);
  return at.toISOString();
}

/** AdminForth's filters for the list; a column the viewer may not read is never named (the query guard refuses it). */
export function payoutFilters(query: ListQuery, canReadDestination: boolean): Filter[] {
  const filters: Filter[] = [];
  if (query.status !== "all") filters.push({ field: "status", operator: "eq", value: query.status });
  if (query.network !== "all") filters.push({ field: "blockchain_id", operator: "eq", value: query.network });
  const from = dayStart(query.from);
  if (from) filters.push({ field: "created_at", operator: "gte", value: from });
  const until = dayStart(query.to, 1);
  if (until) filters.push({ field: "created_at", operator: "lt", value: until });
  const text = query.q.trim();
  if (text !== "") {
    const fields = ["external_id", "id", ...(canReadDestination ? [DESTINATION] : [])];
    filters.push({
      operator: "or",
      subFilters: fields.map((field) => ({ field, operator: "ilike", value: literal(text) })),
    });
  }
  return filters;
}

/** The Filters button's count: network and each day set. */
export function filtersOn(query: ListQuery): number {
  return (query.network !== "all" ? 1 : 0) + (query.from ? 1 : 0) + (query.to ? 1 : 0);
}

/** The sort, with the id after it so equal values keep one order across pages. */
export function payoutSort(sort: Sort, canReadDestination: boolean): { field: string; direction: "asc" | "desc" }[] {
  const chosen = sort.field === DESTINATION && !canReadDestination ? DEFAULT_SORT : sort;
  const direction = chosen.up ? "asc" : "desc";
  return [
    { field: chosen.field, direction },
    { field: "id", direction },
  ];
}

const HEADS: { field: SortField; label: string; end?: boolean }[] = [
  { field: "external_id", label: "Reference" },
  { field: "blockchain_id", label: "Network" },
  { field: DESTINATION, label: "To" },
  { field: "status", label: "Status" },
  { field: "amount", label: "Amount", end: true },
  { field: "created_at", label: "Created", end: true },
];

/** The column heads; To sorts only for a viewer who may read it. */
export function sortHeads(sort: Sort, canReadDestination: boolean) {
  return HEADS.map((head) => {
    const on = sort.field === head.field;
    return {
      ...head,
      on,
      end: Boolean(head.end),
      sortable: head.field !== DESTINATION || canReadDestination,
      sr: on ? (sort.up ? ", sorted up" : ", sorted down") : ", sort",
    };
  });
}

/** The page asked for, inside the total, and the footer's "1–10 of 16". */
export function pageOf(page: number, total: number) {
  const last = Math.max(0, Math.ceil(total / PAGE_SIZE) - 1);
  const at = Math.min(Math.max(0, Math.trunc(page) || 0), last);
  const offset = at * PAGE_SIZE;
  return {
    page: at,
    offset,
    range: total > 0 ? `${offset + 1}–${Math.min(total, offset + PAGE_SIZE)} of ${total}` : "0 of 0",
    first: at === 0,
    last: at === last,
  };
}

/** The merchant's reference; the console's own (console:<submission id>) as "Console · 5c0e7f…". */
export function referenceText(externalId: unknown): string {
  const text = typeof externalId === "string" ? externalId : "";
  if (text.startsWith("console:")) return `Console · ${text.slice("console:".length, "console:".length + 6)}…`;
  return text || "—";
}

const amountText = (value: unknown) => {
  const shown = formatAssetAmount(value);
  return `${shown.text}${shown.truncated ? "…" : ""}`;
};

/** What the chain charged, in the network's coin; while unsent, the fee policy; a failure that paid none, None. */
export function payoutFee(record: Record<string, unknown>): string {
  if (record._fee !== null && record._fee !== undefined && record._fee !== "") {
    return `${amountText(record._fee)} ${typeof record._fee_symbol === "string" ? record._fee_symbol : ""}`.trim();
  }
  if (record.status === "failed") return "None";
  // Only an EVM payout's speed means anything; another network's stored "normal" decides nothing.
  const policy = typeof record.fee_policy === "string" && takesFeePolicy(record._chain_code) ? record.fee_policy : "";
  return policy ? `${policy.charAt(0).toUpperCase()}${policy.slice(1)}` : "—";
}

/** Dollars for an amount of a coin (by its code), from its fresh usable price only; "" without one. */
export function usdOf(amount: string | null, coinCode: string, rates: Rate[], now: number): string {
  const rate = rates.find((entry) => entry.coin_code === coinCode);
  if (amount === null || !rate?.price || !isPositiveExactDecimal(rate.price) || !referenceState(rate, now).eligible)
    return "";
  try {
    return usdText(multiplyExactDecimals(amount, rate.price));
  } catch {
    return "";
  }
}

export type PayoutRow = PayoutMark & {
  id: string;
  idShort: string;
  ref: string;
  network: string;
  chain: string;
  /** The short destination, or Withheld; toFull is null when withheld. */
  to: string;
  toFull: string | null;
  amount: string;
  ago: string;
  at: string;
  fee: string;
  href: string;
};

export type DetailRow = { label: string; value: string; copy?: string; what?: string; chain?: string; muted?: boolean };

const UNSENT = new Set(["queued", "signing"]);
const text = (value: unknown) => (typeof value === "string" ? value : "");

/** The payout page's closed Details: what the artboards draw for its state, and why it waits or failed in full. */
export function payoutDetails(
  record: Record<string, unknown>,
  options: { canReadDestination: boolean; canReadTag: boolean; inTreasury: string | null; now: number },
): { why: string; rows: DetailRow[] } {
  const row = payoutRow(record, options);
  const status = text(record.status);
  const hash = text(record.tx_hash);
  const block = text(record._block);
  const rows: DetailRow[] = [{ label: "Network", value: row.network, chain: row.chain }];
  // A sent payout names its destination on top, beside the amount.
  if (!hash)
    rows.push(
      row.toFull
        ? { label: "To", value: row.to, copy: row.toFull, what: "address" }
        : { label: "To", value: "Withheld", muted: true },
    );
  // Only XRPL takes a tag (usesDestinationTag); the column is withheld with its own key.
  if (record._chain_code === "xrpl") {
    const tag = record.destination_tag;
    rows.push(
      options.canReadTag
        ? { label: "Tag", value: tag === null || tag === undefined || tag === "" ? "None" : String(tag) }
        : { label: "Tag", value: "Withheld", muted: true },
    );
  }
  if (UNSENT.has(status)) rows.push({ label: "Requested", value: row.ago });
  if (record._fee !== null && record._fee !== undefined && record._fee !== "")
    rows.push({ label: "Fee", value: row.fee });
  if (block)
    rows.push({ label: "Block", value: /^\d+$/.test(block) ? block.replace(/\B(?=(\d{3})+(?!\d))/g, ",") : block });
  if (!UNSENT.has(status)) rows.push({ label: "Created", value: row.at });
  if (status === "confirmed" && text(record.completed_at))
    rows.push({ label: "Confirmed", value: formatConsoleDateTime(record.completed_at) });
  if (options.inTreasury) rows.push({ label: "In the treasury", value: options.inTreasury });
  rows.push({ label: "Requested by", value: text(record.external_id).startsWith("console:") ? "Console" : "API" });
  // Why the approval held it, and who let it go: kept once it is approved or rejected.
  if (text(record.approval_reason) && status !== "needs_approval")
    rows.push({ label: "Waited for approval", value: text(record.approval_reason) });
  if (text(record.approved_by))
    rows.push({
      label: "Approved by",
      value: `${text(record.approved_by)}, ${formatConsoleDateTime(record.approved_at)}`,
    });
  if (hash) rows.push({ label: "Hash", value: shortAddress(hash), copy: hash, what: "transaction hash" });
  rows.push({ label: "Payout ID", value: row.idShort, copy: row.id, what: "payout ID" });
  if (status !== "confirmed" && Number(record.attempt_count) > 0)
    rows.push({ label: "Attempts", value: attemptsView(record).text });
  const view = withdrawalView(record);
  const error = status === "failed" ? text(record.failure_message) || text(record.last_error) : view.raw;
  if (error) rows.push({ label: "Error", value: error });
  return { why: view.why, rows };
}

export function payoutRow(
  record: Record<string, unknown>,
  options: { canReadDestination: boolean; now: number },
): PayoutRow {
  const id = String(record.id ?? "");
  const destination = typeof record.destination_address === "string" ? record.destination_address : "";
  const readable = options.canReadDestination && destination !== "";
  const symbol = typeof record._asset_symbol === "string" ? record._asset_symbol : "";
  const created = typeof record.created_at === "string" ? record.created_at : null;
  return {
    ...payoutMark(record),
    id,
    idShort: id.length > 12 ? `${id.slice(0, 6)}…${id.slice(-6)}` : id,
    ref: referenceText(record.external_id),
    network: networkTitle(record._chain_name, record._chain_network),
    chain: typeof record._chain_name === "string" ? record._chain_name : "",
    to: readable ? shortAddress(destination) : "Withheld",
    toFull: readable ? destination : null,
    amount: `−${amountText(record.amount)} ${symbol}`.trim(),
    ago: agoText(created, options.now),
    at: formatConsoleDateTime(created),
    fee: payoutFee(record),
    href: `/resource/withdrawals/show/${encodeURIComponent(id)}`,
  };
}
