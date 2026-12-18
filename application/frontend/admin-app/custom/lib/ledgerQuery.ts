// The Payments, Transactions and Payouts lists: what they ask AdminForth's list for, the filters their URL holds, and
// each row as the S table draws it.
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
import { NO_BLOCKCHAIN, inDeploymentMode } from "../shared/networkMode.js";
import { STATUS_TABS as PAYOUT_STATUSES, dayStart, literal, rowUsd, type Filter } from "./payoutList.js";

export type LedgerKind = "payments" | "transactions" | "payouts";
export type When = "any" | "today" | "7" | "30" | "custom";
export type Sort = { field: string; up: boolean };
// scope: what a link narrowed the list to, each a pill of its own: a customer's deposit address (named by its customer),
// a wallet, one asset exactly, the treasury, the menu's other mode.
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

export const STATUS_TABS: Record<LedgerKind, readonly { id: string; label: string }[]> = {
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
  payouts: PAYOUT_STATUSES,
};

export const WHEN_OPTIONS: { id: When; label: string }[] = [
  { id: "any", label: "Any time" },
  { id: "today", label: "Today" },
  { id: "7", label: "Past 7 days" },
  { id: "30", label: "Past 30 days" },
  { id: "custom", label: "Custom" },
];

// field null: not sortable. No head sorts by an address, which a viewer may not read.
export const LEDGER_HEADS: Record<
  Exclude<LedgerKind, "payouts">,
  { label: string; field: string | null; end?: boolean }[]
> = {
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
  payments: ["deposit_wallet_id", "chain_asset_id"],
  transactions: ["wallet_id", "chain_asset_id", "network_mode"],
  payouts: ["chain_asset_id"],
};
// The column each list's status and time filters read; a chart counts a day by the same time column.
export const STATUS_FIELD: Record<LedgerKind, string> = { payments: "state", transactions: "state", payouts: "status" };
export const TIME_FIELD: Record<LedgerKind, string> = {
  payments: "event_time",
  transactions: "event_time",
  payouts: "created_at",
};
const DAY = 86_400_000;

/** The time filter as a window over the list's time column: today, the past 7 or 30 days, or whole UTC days. */
export function windowOf(query: LedgerQuery, now: number, field = "event_time"): Filter[] {
  if (query.when === "today")
    return [{ field, operator: "gte", value: new Date(Math.floor(now / DAY) * DAY).toISOString() }];
  if (query.when === "7" || query.when === "30") {
    return [{ field, operator: "gte", value: new Date(now - Number(query.when) * DAY).toISOString() }];
  }
  if (query.when !== "custom") return [];
  const filters: Filter[] = [];
  const from = dayStart(query.from);
  if (from) filters.push({ field, operator: "gte", value: from });
  const until = dayStart(query.to, 1);
  if (until) filters.push({ field, operator: "lt", value: until });
  return filters;
}

/** What a list needs beyond its query: the treasury's wallets, and an asset symbol's assets (Payouts name no symbol). */
export type ListContext = { treasuryWallets?: readonly string[]; assetIds?: (symbol: string) => readonly string[] };

// An IN of nothing would be a syntax error: the nil uuid matches nothing instead.
const anyOf = (field: string, ids: readonly string[] | undefined): Filter => ({
  field,
  operator: "in",
  value: ids?.length ? [...ids] : [NO_BLOCKCHAIN],
});

/** AdminForth's filters for a list; an address column is named only under its key (AdminForth refuses it otherwise). */
export function ledgerFilters(
  kind: LedgerKind,
  query: LedgerQuery,
  keys: AddressKeys,
  now: number,
  context: ListContext = {},
): Filter[] {
  const filters: Filter[] = [];
  if (query.status !== "all") filters.push({ field: STATUS_FIELD[kind], operator: "eq", value: query.status });
  if (query.network !== "all") filters.push({ field: "blockchain_id", operator: "eq", value: query.network });
  if (query.asset !== "all")
    filters.push(
      kind === "payouts"
        ? anyOf("chain_asset_id", context.assetIds?.(query.asset))
        : { field: "symbol", operator: "eq", value: query.asset },
    );
  filters.push(...windowOf(query, now, TIME_FIELD[kind]));
  const text = query.q.trim();
  if (text !== "") {
    if (kind === "payments") filters.push({ field: "customer", operator: "ilike", value: literal(text) });
    else {
      // A movement's id is wallet:asset:transaction, so it also finds a wallet ID or an on-chain record ID.
      const fields =
        kind === "payouts"
          ? ["external_id", "id", ...(keys.recipient ? ["destination_address"] : [])]
          : [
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
  if (kind === "transactions" && query.scope.treasury) filters.push(anyOf("wallet_id", context.treasuryWallets));
  return filters;
}

/** A new search; on Payments it names another customer, so it drops the one a link named exactly. */
export function searchPatch(kind: LedgerKind, q: string, scope: Record<string, string>): Partial<LedgerQuery> {
  if (kind !== "payments") return { q };
  const { deposit_wallet_id: _named, customer: _name, ...kept } = scope;
  return { q, scope: kept };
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

// The legacy filter__ links JSON-encode each value, as AdminForth's ListView does.
function linked(raw: unknown): string | null {
  if (typeof raw !== "string") return null;
  try {
    const value = JSON.parse(raw);
    return typeof value === "string" && value !== "" ? value : null;
  } catch {
    return null;
  }
}

const isDay = (value: string) => dayStart(value) !== null;

/**
 * The list a URL opens: its filters as listUrl writes them (a chart's mark, a shared link, Back), and the filter__
 * links the menu and the wallet pages still make. The menu's network_mode is this deployment's own, the fence's
 * default: only the other mode narrows anything.
 */
export function linkedQuery(kind: LedgerKind, raw: Record<string, unknown>, mode: "testnet" | "mainnet"): LedgerQuery {
  const query: LedgerQuery = {
    ...DEFAULT_QUERY,
    sort: kind === "payouts" ? { field: "created_at", up: false } : DEFAULT_QUERY.sort,
    scope: {},
  };
  const text = (key: string) => (typeof raw[key] === "string" ? raw[key] : "");
  const legacy = (field: string) => (kind === "transactions" ? (linked(raw[`filter__${field}__eq`]) ?? "") : "");
  query.network = text("network") || legacy("blockchain_id") || "all";
  const status = text("status") || legacy("state");
  if (status !== "all" && STATUS_TABS[kind].some((tab) => tab.id === status)) query.status = status;
  query.asset = text("asset") || "all";
  query.q = text("q");
  const [day, from, to] = [text("day"), text("from"), text("to")];
  if (isDay(day)) Object.assign(query, { when: "custom", from: day, to: day });
  else if (isDay(from) || isDay(to))
    Object.assign(query, { when: "custom", from: isDay(from) ? from : "", to: isDay(to) ? to : "" });
  else if (["today", "7", "30"].includes(text("when"))) query.when = text("when") as When;
  const scope = (field: string, value: string) => {
    if (value && SCOPE_FIELDS[kind].includes(field)) query.scope[field] = value;
  };
  scope("deposit_wallet_id", text("deposit_wallet"));
  // A customer named exactly is a pill of its own; named alone, it is a search, by substring.
  if (query.scope.deposit_wallet_id) query.scope.customer = text("customer");
  else if (kind === "payments" && text("customer")) query.q = text("customer");
  scope("wallet_id", text("wallet") || legacy("wallet_id"));
  scope("chain_asset_id", text("asset_id") || legacy("chain_asset_id"));
  const other = text("mode") || legacy("network_mode");
  if ((other === "testnet" || other === "mainnet") && other !== mode) scope("network_mode", other);
  if (kind === "transactions" && text("treasury") === "1") query.scope.treasury = "1";
  return query;
}

/** The URL of a list's filters, which linkedQuery reads back: a shared link or Back opens the same list. */
export function listUrl(query: LedgerQuery): Record<string, string> {
  const url: Record<string, string> = {};
  const scope = query.scope;
  if (scope.deposit_wallet_id) {
    url.deposit_wallet = scope.deposit_wallet_id;
    if (scope.customer) url.customer = scope.customer;
  }
  if (scope.treasury) url.treasury = "1";
  if (scope.wallet_id) url.wallet = scope.wallet_id;
  if (query.network !== "all") url.network = query.network;
  if (query.asset !== "all") url.asset = query.asset;
  if (scope.chain_asset_id) url.asset_id = scope.chain_asset_id;
  if (query.when === "custom") {
    if (query.from && query.from === query.to) url.day = query.from;
    else {
      if (query.from) url.from = query.from;
      if (query.to) url.to = query.to;
    }
  } else if (query.when !== "any") url.when = query.when;
  if (query.status !== "all") url.status = query.status;
  if (scope.network_mode) url.mode = scope.network_mode;
  if (query.q.trim()) url.q = query.q;
  return url;
}

export type PillKey = "customer" | "treasury" | "wallet" | "network" | "asset" | "assetId" | "time" | "status" | "mode";
export type Pill = { key: PillKey; text: string; what: string };
/** How a pill names what a link narrowed to: a network by its id, an asset by its id. */
export type PillNames = { network: (id: string) => string; asset: (id: string) => string };

const dateText = (day: string, withYear = true) =>
  new Intl.DateTimeFormat("en-GB", {
    day: "numeric",
    month: "short",
    ...(withYear ? { year: "numeric" } : {}),
    timeZone: "UTC",
  }).format(new Date(`${day}T00:00:00Z`));

/** The time filter in words: a day, a range of days, or the preset. */
export function timeText(query: Pick<LedgerQuery, "when" | "from" | "to">): string {
  if (query.when !== "custom") return WHEN_OPTIONS.find((option) => option.id === query.when)?.label ?? "";
  if (query.from && query.from === query.to) return dateText(query.from);
  if (query.from && query.to)
    return `${dateText(query.from, query.from.slice(0, 4) !== query.to.slice(0, 4))} – ${dateText(query.to)}`;
  if (query.from) return `From ${dateText(query.from)}`;
  return query.to ? `Until ${dateText(query.to)}` : "";
}

/** Each filter set, as the pill the bar shows for it, what a link narrowed first. */
export function pillsOf(kind: LedgerKind, query: LedgerQuery, names: PillNames): Pill[] {
  const pills: Pill[] = [];
  const add = (key: PillKey, text: string, what: string) => text && pills.push({ key, text, what });
  const scope = query.scope;
  if (scope.deposit_wallet_id) add("customer", scope.customer || "One customer", "customer");
  if (scope.treasury) add("treasury", "Treasury", "treasury");
  if (scope.wallet_id) add("wallet", `Wallet ${scope.wallet_id.slice(0, 8)}`, "wallet");
  if (query.network !== "all") add("network", names.network(query.network) || "One network", "network");
  if (query.asset !== "all") add("asset", query.asset, "asset");
  if (scope.chain_asset_id) add("assetId", names.asset(scope.chain_asset_id) || "One asset", "asset");
  if (query.when !== "any") add("time", timeText(query), "time");
  if (query.status !== "all")
    add("status", STATUS_TABS[kind].find((tab) => tab.id === query.status)?.label ?? query.status, "status");
  if (scope.network_mode) add("mode", scope.network_mode === "mainnet" ? "Mainnet" : "Testnet", "network mode");
  return pills;
}

/** The query without that pill's filter. */
export function dropPill(query: LedgerQuery, key: PillKey): LedgerQuery {
  const scope = { ...query.scope };
  const next: LedgerQuery = { ...query, scope, page: 0 };
  if (key === "customer") {
    delete scope.deposit_wallet_id;
    delete scope.customer;
  }
  if (key === "treasury") delete scope.treasury;
  if (key === "wallet") delete scope.wallet_id;
  if (key === "assetId") delete scope.chain_asset_id;
  if (key === "mode") delete scope.network_mode;
  if (key === "network") next.network = "all";
  if (key === "asset") next.asset = "all";
  if (key === "status") next.status = "all";
  if (key === "time") Object.assign(next, { when: "any", from: "", to: "" });
  return next;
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
    usd: rowUsd(record.amount, record._usd_rate),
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
