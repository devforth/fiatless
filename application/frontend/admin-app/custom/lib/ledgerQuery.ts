// The Payments and Transactions lists: what they ask AdminForth's list for, and each row as the S table draws it.
import {
  EXPLORER_TX_ANNOTATION,
  OWN_WALLET_ANNOTATION,
  addressIdentity,
  counterpartyField,
  foreignKeyOf,
  shortAddress,
} from "../shared/addressDisplay.js";
import { networkTitle } from "../shared/chainHue.js";
import { confirmationMark, listStatus } from "../shared/confirmationProgress.js";
import { formatConsoleUtc } from "../shared/consoleDate.js";
import { formatAssetAmount, isNonZeroExactDecimal, isPositiveExactDecimal } from "../shared/exactDecimal.js";
import { agoText } from "../shared/homeBalances.js";
import { inDeploymentMode } from "../shared/networkMode.js";
import { dayStart, literal, type Filter } from "./payoutList.js";

export type LedgerKind = "payments" | "transactions";
export type When = "any" | "today" | "7" | "30" | "custom";
export type Sort = { field: string; up: boolean };
// scope: what a link narrowed the list to (a customer, a wallet's asset, the menu's mode); Clear drops it.
export type LedgerQuery = {
  q: string;
  status: string;
  network: string;
  asset: string;
  when: When;
  from: string;
  to: string;
  sort: Sort;
  page: number;
  scope: Record<string, string>;
};
/** The address keys a viewer holds: the other side of a movement shows only under its own key. */
export type AddressKeys = { sender: boolean; recipient: boolean };

export const DEFAULT_QUERY: LedgerQuery = {
  q: "",
  status: "all",
  network: "all",
  asset: "all",
  when: "any",
  from: "",
  to: "",
  sort: { field: "event_time", up: false },
  page: 0,
  scope: {},
};

export const STATUS_TABS: Record<LedgerKind, { id: string; label: string }[]> = {
  payments: [
    { id: "all", label: "All" },
    { id: "detected", label: "Pending" },
    { id: "confirming", label: "Confirming" },
    { id: "confirmed", label: "Confirmed" },
  ],
  transactions: [
    { id: "all", label: "All" },
    { id: "detected", label: "Pending" },
    { id: "confirming", label: "Confirming" },
    { id: "confirmed", label: "Confirmed" },
    { id: "reverted", label: "Reverted" },
  ],
};

export const WHEN_OPTIONS: { id: When; label: string }[] = [
  { id: "any", label: "Any time" },
  { id: "today", label: "Today" },
  { id: "7", label: "Past 7 days" },
  { id: "30", label: "Past 30 days" },
  { id: "custom", label: "Custom" },
];

// field null: not sortable. No head sorts by an address, which a viewer may not read.
export const LEDGER_HEADS: Record<LedgerKind, { label: string; field: string | null; end?: boolean }[]> = {
  payments: [
    { label: "Time", field: "event_time" },
    { label: "Customer", field: "customer" },
    { label: "Network", field: "blockchain_id" },
    { label: "Status", field: "state" },
    { label: "Amount", field: null, end: true },
  ],
  transactions: [
    { label: "Time", field: "event_time" },
    { label: "Network", field: "blockchain_id" },
    { label: "Counterparty", field: null },
    { label: "Status", field: "state" },
    { label: "Amount", field: null, end: true },
  ],
};

const SORTABLE = new Set(["event_time", "customer", "blockchain_id", "state"]);
const SCOPE_FIELDS: Record<LedgerKind, readonly string[]> = {
  payments: ["deposit_wallet_id"],
  transactions: ["wallet_id", "chain_asset_id", "network_mode"],
};
const DAY = 86_400_000;

/** The time filter as an event_time window: today, the past 7 or 30 days, or whole UTC days from and to. */
export function windowOf(query: LedgerQuery, now: number): Filter[] {
  if (query.when === "today")
    return [{ field: "event_time", operator: "gte", value: new Date(Math.floor(now / DAY) * DAY).toISOString() }];
  if (query.when === "7" || query.when === "30") {
    return [{ field: "event_time", operator: "gte", value: new Date(now - Number(query.when) * DAY).toISOString() }];
  }
  if (query.when !== "custom") return [];
  const filters: Filter[] = [];
  const from = dayStart(query.from);
  if (from) filters.push({ field: "event_time", operator: "gte", value: from });
  const until = dayStart(query.to, 1);
  if (until) filters.push({ field: "event_time", operator: "lt", value: until });
  return filters;
}

/** AdminForth's filters for a list; an address column is named only under its key (the query guard refuses it otherwise). */
export function ledgerFilters(kind: LedgerKind, query: LedgerQuery, keys: AddressKeys, now: number): Filter[] {
  const filters: Filter[] = [];
  if (query.status !== "all") filters.push({ field: "state", operator: "eq", value: query.status });
  if (query.network !== "all") filters.push({ field: "blockchain_id", operator: "eq", value: query.network });
  if (query.asset !== "all") filters.push({ field: "symbol", operator: "eq", value: query.asset });
  filters.push(...windowOf(query, now));
  const text = query.q.trim();
  if (text !== "") {
    if (kind === "payments") filters.push({ field: "customer", operator: "ilike", value: literal(text) });
    else {
      // The id is wallet:asset:transaction, so it also finds a wallet ID or an on-chain record ID.
      const fields = [
        "tx_hash",
        "id",
        ...(keys.sender ? ["sender_address"] : []),
        ...(keys.recipient ? ["recipient_address"] : []),
      ];
      filters.push({
        operator: "or",
        subFilters: fields.map((field) => ({ field, operator: "ilike" as const, value: literal(text) })),
      });
    }
  }
  for (const field of SCOPE_FIELDS[kind])
    if (query.scope[field]) filters.push({ field, operator: "eq", value: query.scope[field] });
  return filters;
}

/** A new search; on Payments it names another customer, so it drops the one View all named exactly. */
export function searchPatch(kind: LedgerKind, q: string): Partial<LedgerQuery> {
  return kind === "payments" ? { q, scope: {} } : { q };
}

/** The sort, with the id after it so rows of one time (an airdrop) keep one order across pages. */
export function ledgerSort(sort: Sort): { field: string; direction: "asc" | "desc" }[] {
  const chosen = SORTABLE.has(sort.field) ? sort : DEFAULT_QUERY.sort;
  const direction = chosen.up ? "asc" : "desc";
  return [
    { field: chosen.field, direction },
    { field: "id", direction },
  ];
}

// AdminForth's ListView links JSON-encode each value.
function linked(raw: unknown): string | null {
  if (typeof raw !== "string") return null;
  try {
    const value = JSON.parse(raw);
    return typeof value === "string" && value !== "" ? value : null;
  } catch {
    return null;
  }
}

/**
 * The list a link opens: Customer's View all (its name, network and exact deposit wallet), the network and wallet pages'
 * filter__ links. The menu's network_mode is this deployment's own, the fence's default: only the other mode narrows anything.
 */
export function linkedQuery(kind: LedgerKind, raw: Record<string, unknown>, mode: "testnet" | "mainnet"): LedgerQuery {
  const query: LedgerQuery = { ...DEFAULT_QUERY, scope: {} };
  const text = (value: unknown) => (typeof value === "string" ? value : "");
  if (kind === "payments") {
    query.q = text(raw.customer);
    query.network = text(raw.network) || "all";
    // The name searches by substring, which another customer's can contain.
    if (text(raw.deposit_wallet)) query.scope = { deposit_wallet_id: text(raw.deposit_wallet) };
    return query;
  }
  query.network = linked(raw.filter__blockchain_id__eq) ?? "all";
  const status = linked(raw.filter__state__eq);
  if (status && STATUS_TABS.transactions.some((tab) => tab.id === status)) query.status = status;
  for (const field of SCOPE_FIELDS.transactions) {
    const value = linked(raw[`filter__${field}__eq`]);
    if (value && (field !== "network_mode" || ((value === "testnet" || value === "mainnet") && value !== mode)))
      query.scope[field] = value;
  }
  return query;
}

/** This deployment's networks from a list's network dropdown (labels "Bitcoin (SIGNET)"), named as people say them. */
export function networkOptions(items: unknown, mainnet: boolean): { id: string; label: string; chain: string }[] {
  const options: { id: string; label: string; chain: string }[] = [];
  for (const item of Array.isArray(items) ? items : []) {
    const parts = typeof item?.label === "string" ? /^(.*) \(([^()]*)\)$/.exec(item.label) : null;
    if (!parts || typeof item.value !== "string" || !inDeploymentMode(parts[2].toUpperCase(), mainnet)) continue;
    options.push({ id: item.value, label: networkTitle(parts[1], parts[2]), chain: parts[1] });
  }
  return options.sort((a, b) => a.label.localeCompare(b.label));
}

/** Each asset symbol of the runtime catalog once. */
export function assetOptions(assets: unknown): string[] {
  const symbols = (Array.isArray(assets) ? assets : [])
    .map((asset) => asset?.symbol)
    .filter((symbol): symbol is string => typeof symbol === "string" && symbol !== "");
  return [...new Set(symbols)].sort((a, b) => a.localeCompare(b));
}

const amountText = (value: unknown) => {
  const shown = formatAssetAmount(value);
  return `${shown.text}${shown.truncated ? "…" : ""}`;
};

const text = (value: unknown) => (typeof value === "string" ? value : "");

function common(record: Record<string, unknown>, now: number) {
  const mark = confirmationMark(record);
  const at = text(record.event_time) || null;
  return {
    id: String(record.id ?? ""),
    mark,
    status: listStatus(mark),
    tone: mark.tone,
    icon: mark.icon,
    network: networkTitle(record._chain_name, record._chain_network),
    chain: text(record._chain_name),
    ago: agoText(at, now),
    at: formatConsoleUtc(at),
  };
}

export function paymentRow(record: Record<string, unknown>, now: number) {
  return {
    ...common(record, now),
    customer: text(record.customer),
    amount: `+${amountText(record.amount)} ${text(record.symbol)}`.trim(),
  };
}

export function movementRow(record: Record<string, unknown>, keys: AddressKeys, now: number) {
  const base = common(record, now);
  const value = record.wallet_amount;
  const amount = amountText(value).replace(/^-/, "");
  const sign = isPositiveExactDecimal(value) ? "+" : isNonZeroExactDecimal(value) ? "−" : "";
  const field = counterpartyField(record);
  let direction = "",
    party = "—",
    partyFull = "",
    ours = false;
  if (field && !(field === "sender_address" ? keys.sender : keys.recipient)) party = "Withheld";
  else if (field) {
    const identity = addressIdentity(record, field);
    if (identity.full === "") {
      // A UTXO credit has no single sender, so none is invented.
      party = field === "sender_address" && record._chain_code === "bitcoin" ? "Multiple inputs" : "Not recorded";
    } else {
      party = identity.short;
      partyFull = identity.full;
      direction = field === "sender_address" ? "from" : "to";
      ours = identity.kind === "ours";
    }
  }
  const signed = `${sign}${amount} ${text(record.symbol)}`.trim();
  return {
    ...base,
    direction,
    party,
    partyFull,
    ours,
    amount: signed,
    quiet: record.state === "reverted",
    label: `${signed} on ${base.network}, ${base.ago}`,
    href: `/resource/wallet_transactions/show/${encodeURIComponent(base.id)}`,
  };
}

/** Where a payment's or a movement's names lead, for a viewer who may open each page; "" where not (a merchant). */
export function recordLinks(record: Record<string, unknown>, may: (key: string) => boolean) {
  const network = foreignKeyOf(record, "blockchain_id");
  const customer = text(record.deposit_wallet_id);
  const id = text(record.id);
  return {
    customer:
      customer && may("deposit_wallets:show") ? `/resource/deposit_wallets/show/${encodeURIComponent(customer)}` : "",
    network: network && may("blockchains:show") ? `/resource/blockchains/show/${encodeURIComponent(network)}` : "",
    // A payment's movement has its id, under Transactions.
    record: id && may("wallet_transactions:show") ? `/resource/wallet_transactions/show/${encodeURIComponent(id)}` : "",
    explorer: text(record[EXPLORER_TX_ANNOTATION]),
  };
}

export type Fact = { label: string; value: string; copy?: string; what?: string; muted?: boolean };
export type Party = { label: string; value: string; full: string; ours: boolean };

/**
 * A transaction page: a wallet's movement, or a payment by the same id. The movement's own side is its wallet (a
 * transaction's recipient can be a token contract), the other side the transaction's; each shows only under its key,
 * the fee only under both sides' (it would tell what a hidden side moved), and its IDs copy.
 */
export function transactionView(
  record: Record<string, unknown>,
  resourceId: "wallet_transactions" | "payments",
  keys: { from: boolean; to: boolean; own: boolean },
) {
  const payment = resourceId === "payments";
  const value = payment ? record.amount : record.wallet_amount;
  const sign = isPositiveExactDecimal(value) ? "+" : isNonZeroExactDecimal(value) ? "−" : "";
  const hash = text(record.tx_hash);
  const party = (label: string, column: string, readable: boolean, ours: boolean): Party => {
    const full = readable ? text(record[column]) : "";
    if (!readable) return { label, value: "Withheld", full, ours: false };
    if (!full)
      return {
        label,
        value: column === "sender_address" && record._chain_code === "bitcoin" ? "Multiple inputs" : "Not recorded",
        full,
        ours: false,
      };
    return { label, value: shortAddress(full), full, ours: ours || addressIdentity(record, column).kind === "ours" };
  };
  const own = (label: string): Party => {
    const full = keys.own ? text(record[OWN_WALLET_ANNOTATION]) : "";
    return full
      ? { label, value: shortAddress(full), full, ours: true }
      : { label, value: keys.own ? "Not recorded" : "Withheld", full, ours: false };
  };
  // A credit came from its sender to our wallet, a debit left our wallet for its recipient; a zero movement has no side.
  const side = payment ? null : counterpartyField(record);
  const parties = payment
    ? [party("From", "sender_address", keys.from, false), party("To", "deposit_address", keys.to, true)]
    : side === "sender_address"
      ? [party("From", "sender_address", keys.from, false), own("To")]
      : side === "recipient_address"
        ? [own("From"), party("To", "recipient_address", keys.to, false)]
        : [party("From", "sender_address", keys.from, false), party("To", "recipient_address", keys.to, false)];
  // The on-chain record is a foreign key, which AdminForth hands over as { label, pk }.
  const id = (label: string, column: string): Fact | null => {
    const full = foreignKeyOf(record, column) ?? "";
    return full ? { label, value: shortAddress(full), copy: full, what: label } : null;
  };
  const fee =
    payment || record.fee === null || record.fee === undefined || record.fee === ""
      ? null
      : keys.from && keys.to
        ? `${amountText(record.fee)} ${text(record._native_symbol)}`.trim()
        : "Withheld";
  return {
    mark: confirmationMark(record),
    amount: `${sign}${amountText(value).replace(/^-/, "")} ${text(record.symbol)}`.trim(),
    title: hash ? shortAddress(hash) : payment ? "Payment" : "Transaction",
    hash,
    block: grouped(record.block_position),
    at: formatConsoleUtc(record.event_time),
    // A payment's To is its customer's deposit address, ours by definition.
    parties,
    credit: payment || side === "sender_address",
    fee,
    ids: (payment
      ? [id("Payment ID", "id"), id("Record ID", "chain_transaction_id")]
      : [id("Wallet ID", "wallet_id"), id("Movement ID", "id"), id("Record ID", "chain_transaction_id")]
    ).filter((fact): fact is Fact => fact !== null),
  };
}

const grouped = (value: unknown) => {
  const digits = String(value ?? "");
  return /^\d+$/.test(digits) ? digits.replace(/\B(?=(\d{3})+(?!\d))/g, ",") : "";
};

/** A payment's From and To (copy only under their keys) and its closed Details, as the drawer lists them. */
export function paymentFacts(record: Record<string, unknown>, keys: { sender: boolean; deposit: boolean }) {
  const party = (label: string, column: string, readable: boolean) => {
    const full = readable ? text(record[column]) : "";
    if (!readable) return { label, value: "Withheld", full };
    if (full) return { label, value: shortAddress(full), full };
    return {
      label,
      value: column === "sender_address" && record._chain_code === "bitcoin" ? "Multiple inputs" : "Not recorded",
      full,
    };
  };
  const mark = confirmationMark(record);
  const hash = text(record.tx_hash);
  const details: Fact[] = [];
  if (hash) details.push({ label: "Hash", value: shortAddress(hash), copy: hash, what: "hash" });
  const block = grouped(record.block_position);
  if (block) details.push({ label: "Block", value: block });
  if (mark.confirmations) details.push({ label: "Confirmations", value: mark.confirmations });
  if (record.state === "confirmed" && text(record.confirmed_at))
    details.push({ label: "Confirmed", value: formatConsoleUtc(record.confirmed_at) });
  return {
    mark,
    parties: [party("From", "sender_address", keys.sender), party("To", "deposit_address", keys.deposit)],
    details,
  };
}
