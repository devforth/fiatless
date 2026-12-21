// The console's one reader of the backend's published operations (api/fiatless-v1.yaml and api/fiatless-operator.yaml).
// Every answer is copied field by field into the console's own shape, so a public field renamed or removed changes this
// file and nothing past it; publicApi.test.ts checks each field read and each request field against the specs.
import express from "express";
import { BACKEND_TIMEOUT_MS, callFiatless } from "./fiatless.js";
import type { Rate, RateStatus } from "../../custom/shared/rates.js";
import type { CountSubmission, TreasuryAsset, TreasuryNetwork } from "../../custom/shared/treasuryCount.js";
import type { PaymentArrivals } from "../../custom/shared/paymentArrivals.js";
import type { PayoutFee, WithdrawalSubmission } from "../../custom/shared/withdrawalForm.js";
import type {
  BindingState,
  LeftBehind,
  StartOverPreview,
  TreasuryBinding,
} from "../../custom/shared/treasuryBinding.js";
import type { Page, PrivateAddresses, WebhookDelivery, WebhookEndpoint } from "../../custom/shared/webhooks.js";
import type { ApprovalSettings } from "../../custom/shared/payoutApproval.js";
import type { PayoutSends } from "../../custom/shared/consoleDoors.js";

type Body = Record<string, unknown>;
// The backend's JSON, read only in this file.
type Json = any;

/** What a console route sends on: a status and a body in the console's words. */
export type Answer = { status: number; body: Body };

/** Each published operation the console calls, by its operationId; `rule`: its 409 names why a Count's position is not
 * settled; `slow`: the backend may take up to two minutes (the browser waits as long). */
export const OPERATIONS = {
  listAssets: { method: "GET", path: "/assets" },
  listCoins: { method: "GET", path: "/coins" },
  createCoin: { method: "POST", path: "/coins" },
  addEVMNetwork: { method: "POST", path: "/networks" },
  listRates: { method: "GET", path: "/rates" },
  setRateSourceState: { method: "POST", path: "/admin/rates/sources" },
  listBalances: { method: "GET", path: "/balances" },
  getKey: { method: "GET", path: "/key" },
  createPayout: { method: "POST", path: "/payouts" },
  getPayout: { method: "GET", path: "/payouts/{id}" },
  estimatePayoutFee: { method: "GET", path: "/admin/payouts/fee-estimate" },
  getTreasury: { method: "GET", path: "/admin/treasury" },
  countTreasury: { method: "POST", path: "/admin/treasury/counts", rule: true },
  failPayout: { method: "POST", path: "/admin/payouts/{id}/fail", slow: true },
  releaseRepeatedPayout: { method: "POST", path: "/admin/payouts/{id}/release" },
  getPayoutSends: { method: "GET", path: "/admin/payout-sends" },
  setPayoutSends: { method: "POST", path: "/admin/payout-sends" },
  resolveCase: { method: "POST", path: "/admin/cases/{id}/resolve" },
  clearNetworkHalt: { method: "POST", path: "/admin/networks/{network_id}/clear-halt" },
  setAssetCapability: { method: "POST", path: "/admin/assets/{asset_id}/capability" },
  getPayoutApproval: { method: "GET", path: "/admin/payout-approval" },
  setPayoutApproval: { method: "POST", path: "/admin/payout-approval" },
  approvePayout: { method: "POST", path: "/admin/payouts/{id}/approve" },
  rejectPayout: { method: "POST", path: "/admin/payouts/{id}/reject" },
  failConsumedNoncePayout: { method: "POST", path: "/admin/payouts/{id}/fail-consumed-nonce" },
  creditDepositGap: { method: "POST", path: "/admin/deposit-gaps/{id}/credit" },
  reviewUnrequestedArrivals: { method: "GET", path: "/admin/transactions/{id}/unrequested-arrivals" },
  resolveUnrequestedArrivals: { method: "POST", path: "/admin/transactions/{id}/unrequested-arrivals", slow: true },
  listTreasuryBindings: { method: "GET", path: "/admin/treasury-bindings" },
  startNetworkOver: { method: "POST", path: "/admin/treasury-bindings/{id}/start-over", slow: true },
  listWebhookEndpoints: { method: "GET", path: "/webhook-endpoints" },
  registerWebhookEndpoint: { method: "POST", path: "/webhook-endpoints" },
  updateWebhookEndpoint: { method: "POST", path: "/webhook-endpoints/{id}" },
  disableWebhookEndpoint: { method: "POST", path: "/webhook-endpoints/{id}/disable" },
  rotateWebhookEndpointSecret: { method: "POST", path: "/webhook-endpoints/{id}/rotate-secret" },
  listWebhookDeliveries: { method: "GET", path: "/webhook-deliveries" },
  replayWebhookDelivery: { method: "POST", path: "/webhook-deliveries/{id}/replay" },
  getWebhookPrivateAddresses: { method: "GET", path: "/admin/webhooks/private-addresses" },
  setWebhookPrivateAddresses: { method: "POST", path: "/admin/webhooks/private-addresses" },
} as const satisfies Record<string, { method: "GET" | "POST"; path: string; rule?: true; slow?: true }>;

export type Operation = keyof typeof OPERATIONS;

// ---- What the console reads of each answer ----

/** An asset the backend runs here, and whether it takes deposits and payouts now. Its names are the console's. */
export type RunningAsset = { id: string; deposit: boolean; withdraw: boolean };

export function assetPageOf(body: Json): { assets: RunningAsset[]; next: string | null } {
  if (!Array.isArray(body?.data)) throw new Error("the backend listed no assets");
  const assets = body.data.map((asset: Json) => ({
    id: String(asset.id),
    deposit: asset.capabilities?.deposit === true,
    withdraw: asset.capabilities?.payout === true,
  }));
  const next = body.next_cursor;
  return { assets, next: typeof next === "string" && next !== "" ? next : null };
}

/** A coin as the listing dialogs offer it; a new one names only its id, which its page opens by. */
export type ListedCoin = { id: string; code: string; name: string; symbol: string };

const coinOf = (coin: Json): ListedCoin => ({
  id: String(coin.id),
  code: String(coin.code),
  name: String(coin.name),
  symbol: String(coin.symbol),
});

export function coinsOf(body: Json): { data: ListedCoin[] } {
  if (!Array.isArray(body?.data)) throw new Error("the backend listed no coins");
  return { data: body.data.map(coinOf) };
}

export function createdCoinOf(body: Json): { id: string } {
  if (typeof body?.id !== "string" || body.id === "") throw new Error("the backend named no new coin");
  return { id: body.id };
}

/** A network staged to run from the api's next start. */
export function stagedNetworkOf(body: Json): { id: string; status: string; config_digest: string } {
  if (typeof body?.id !== "string" || body.id === "") throw new Error("the backend named no staged network");
  return { id: body.id, status: String(body.status), config_digest: String(body.config_digest) };
}

const RATE_STATUSES: readonly RateStatus[] = ["fresh", "degraded", "disputed", "stale", "unavailable"];
const textOrNull = (value: unknown) => (typeof value === "string" ? value : null);

// Every price the backend sends is USD (price_usd); the console's own answer keeps saying so.
export function ratesOf(body: Json): { data: Rate[]; quote_currency: "USD" } {
  if (!Array.isArray(body?.data)) throw new Error("the backend sent no USD rates");
  return {
    quote_currency: "USD",
    data: body.data.map((rate: Json) => {
      const status: RateStatus = RATE_STATUSES.includes(rate.status) ? rate.status : "unavailable";
      return {
        coin_code: String(rate.code),
        price: textOrNull(rate.price_usd),
        status,
        as_of: textOrNull(rate.as_of),
        expires_at: textOrNull(rate.expires_at),
        // A fresh rate is the one the backend quotes on; no flag says so.
        usable_for_quote: status === "fresh",
      };
    }),
  };
}

/** The ledger's balance of one asset on one network: what payouts may draw on. */
export type LedgerBalance = {
  asset_id: string;
  confirmed: string;
  held: string;
  available: string;
  spendable: boolean;
};

export function balancesOf(body: Json): { balances: LedgerBalance[] } {
  if (!Array.isArray(body?.data)) throw new Error("the backend listed no balances");
  return {
    balances: body.data.map((row: Json) => ({
      asset_id: String(row.asset_id),
      confirmed: String(row.confirmed),
      held: String(row.held),
      available: String(row.available),
      spendable: row.spendable === true,
    })),
  };
}

function treasuryAssetOf(asset: Json): TreasuryAsset {
  const { custody, ledger, funding, transfer_refusal: refusal } = asset;
  const last = funding?.last_count;
  return {
    asset_id: asset.asset_id,
    symbol: asset.symbol,
    decimals: asset.decimals ?? null,
    custody: custody
      ? {
          amount: custody.amount,
          treasury: custody.treasury,
          deposits: custody.deposits,
          deposits_complete: custody.deposits_complete,
          staked: custody.staked ?? null,
          position: custody.position,
          block_hash: custody.block_hash ?? null,
          read_at: custody.read_at,
          source: custody.source,
          verifying: custody.verifying ?? null,
        }
      : null,
    counted: asset.counted ?? null,
    gap: asset.gap ?? null,
    gap_state: asset.gap_state,
    not_settled_reason: asset.not_settled_reason ?? null,
    ledger: { confirmed: ledger?.confirmed, held: ledger?.held, available: ledger?.available },
    payable: asset.payable,
    transfer_refusal: refusal ? { code: refusal.code, since: refusal.since } : null,
    funding: {
      counted: funding?.automatic,
      reason: funding?.reason ?? null,
      counted_since: funding?.counted_since ?? null,
      last_count: last ? { position: last.position, at: last.at, by: last.by, amount: last.amount } : null,
    },
  };
}

export function treasuryOf(body: Json): { networks: TreasuryNetwork[] } {
  if (!Array.isArray(body?.networks)) throw new Error("the backend listed no networks");
  return {
    networks: body.networks.map((network: Json) => ({
      network_id: network.network_id,
      name: network.name,
      namespace: network.namespace ?? "",
      assets: Array.isArray(network.assets) ? network.assets.map(treasuryAssetOf) : [],
    })),
  };
}

/** A landed Count: what it credited (0 for a start). */
export function countOf(body: Json): { gap: string } {
  return { gap: String(body?.gap ?? "") };
}

/** What the console's own key may do that a page asks: create payouts (payouts:write). */
export function keyOf(body: Json): { creates_payouts: boolean } {
  if (!Array.isArray(body?.scopes)) throw new Error("the backend named no scopes");
  return { creates_payouts: body.scopes.includes("payouts:write") };
}

/** A queued payout: its id and status. */
export function payoutOf(body: Json): { id: string; status: string } {
  return { id: String(body?.id ?? ""), status: String(body?.status ?? "") };
}

/** A payout's expected network fee and what the treasury needs for it, in the native asset (PayoutFeeEstimate). */
export function payoutFeeOf(body: Json): PayoutFee {
  return {
    native_symbol: String(body?.native_symbol ?? ""),
    fee: textOrNull(body?.fee),
    reserve: String(body?.reserve ?? "0"),
    payable: String(body?.payable ?? "0"),
    needs: String(body?.needs ?? "0"),
    has: textOrNull(body?.has),
  };
}

/** A payout's status and why it waits, as the backend's own fences read it; null while nothing holds it. */
export function payoutWaitOf(body: Json): { status: string; waiting_reason: string | null } {
  return { status: String(body?.status ?? ""), waiting_reason: textOrNull(body?.waiting_reason) };
}

export function arrivalsReviewOf(body: Json): { arrivals: PaymentArrivals[] } {
  if (!Array.isArray(body?.arrivals)) throw new Error("the backend sent no review");
  return {
    arrivals: body.arrivals.map((row: Json) => ({
      chain_asset_id: row.asset_id,
      symbol: row.symbol,
      incidents: row.incidents,
      amount: row.amount,
      review: row.review,
      shared: row.shared_incidents,
      shared_amount: row.shared_amount,
    })),
  };
}

const BINDING_STATES: readonly BindingState[] = ["bound", "halted", "restart_pending"];
const addressOrNull = (value: unknown) => (typeof value === "string" && value !== "" ? value : null);
const leftBehindOf = (rows: Json): LeftBehind[] =>
  (Array.isArray(rows) ? rows : []).map((row: Json) => ({
    chain_asset_id: String(row.asset_id),
    amount: String(row.amount),
  }));
const countOrZero = (value: unknown) => (Number.isSafeInteger(value) && (value as number) >= 0 ? (value as number) : 0);

function startOverOf(preview: Json): StartOverPreview | null {
  if (preview === null || typeof preview !== "object") return null;
  return {
    reason: preview.reason === "chain_reset" ? "chain_reset" : "seed_changed",
    network_name: String(preview.network_name ?? ""),
    customer_addresses: countOrZero(preview.customer_addresses),
    payments: countOrZero(preview.payments),
    payouts: countOrZero(preview.payouts),
    sweeps: countOrZero(preview.sweeps),
    in_flight: countOrZero(preview.in_flight),
    assets: (Array.isArray(preview.assets) ? preview.assets : []).map((asset: Json) => ({
      chain_asset_id: String(asset.asset_id),
      symbol: String(asset.symbol),
      ledger: String(asset.ledger),
      at_treasury: String(asset.at_treasury),
      at_customer_addresses: String(asset.at_customer_addresses),
    })),
  };
}

/** Each bound network against the seed the backend holds; an unknown state reads as halted. */
export function treasuryBindingsOf(body: Json): { networks: TreasuryBinding[] } {
  if (!Array.isArray(body?.networks)) throw new Error("the backend listed no bindings");
  return {
    networks: body.networks.map((network: Json) => {
      const last = network.last_rebind;
      return {
        network_id: String(network.network_id),
        state: BINDING_STATES.includes(network.state) ? network.state : "halted",
        bound_address: addressOrNull(network.bound_address),
        derived_address: addressOrNull(network.derived_address),
        last_rebind: last
          ? {
              at: String(last.at),
              previous_address: addressOrNull(last.previous_address),
              left_behind: leftBehindOf(last.left_behind),
            }
          : null,
        start_over: startOverOf(network.start_over),
        treasury_used_before: network.treasury_used_before === true,
      };
    }),
  };
}

/** A network started over: what the old treasury held, which stays there. */
export function reboundOf(body: Json): { status: string; left_behind: LeftBehind[] } {
  return { status: String(body?.status ?? ""), left_behind: leftBehindOf(body?.left_behind) };
}

// A secret only where the answer carries one: "in" reads no field, so an answer without it is not read for it.
export function webhookEndpointOf(body: Json): WebhookEndpoint {
  const endpoint: WebhookEndpoint = {
    id: String(body?.id ?? ""),
    url: String(body?.url ?? ""),
    description: textOrNull(body?.description),
    status: String(body?.status ?? ""),
    events: Array.isArray(body?.events) ? body.events.map(String) : null,
    created_at: String(body?.created_at ?? ""),
  };
  if (body !== null && typeof body === "object" && "secret" in body && typeof body.secret === "string")
    endpoint.secret = body.secret;
  return endpoint;
}

function pageOf<T>(body: Json, row: (item: Json) => T): Page<T> {
  if (!Array.isArray(body?.data)) throw new Error("the backend sent no page");
  const next = body.next_cursor;
  return { rows: body.data.map(row), next: typeof next === "string" && next !== "" ? next : null };
}

export const webhookEndpointPageOf = (body: Json): Page<WebhookEndpoint> => pageOf(body, webhookEndpointOf);

const numberOrNull = (value: unknown) => (typeof value === "number" ? value : null);

export function webhookDeliveryOf(body: Json): WebhookDelivery {
  return {
    id: String(body?.id ?? ""),
    endpoint_id: String(body?.endpoint_id ?? ""),
    status: String(body?.status ?? ""),
    attempts: Number(body?.attempt_count ?? 0),
    last_code: numberOrNull(body?.last_status_code),
    last_error: textOrNull(body?.last_error_code),
    next_attempt_at: textOrNull(body?.next_attempt_at),
    created_at: String(body?.created_at ?? ""),
    event: { id: String(body?.event?.id ?? ""), type: String(body?.event?.type ?? "") },
  };
}

export const webhookDeliveryPageOf = (body: Json): Page<WebhookDelivery> => pageOf(body, webhookDeliveryOf);

export function privateAddressesOf(body: Json): PrivateAddresses {
  if (typeof body?.block_private_addresses !== "boolean" || !Array.isArray(body?.allowlist)) {
    throw new Error("the backend sent no private-address setting");
  }
  return { block: body.block_private_addresses, allowlist: body.allowlist.map(String) };
}

// A door whose answer the console reads only as done: the page reads the record again.
export const doneOf = (): Body => ({});

/** The hold on payout sends (PayoutSends), field by field. */
export function payoutSendsOf(body: Json): PayoutSends {
  if (typeof body?.held !== "boolean") throw new Error("the backend sent no hold on payout sends");
  return {
    held: body.held,
    reason: textOrNull(body.reason),
    by: textOrNull(body.by),
    at: textOrNull(body.at),
    queued: countOrZero(body.queued),
    signing: countOrZero(body.signing),
  };
}

/** The install's payout approval (PayoutApproval), field by field. */
export function payoutApprovalOf(body: Json): ApprovalSettings {
  if (typeof body?.mode !== "string") throw new Error("the backend sent no payout approval");
  return {
    mode: body.mode,
    destination_24h_usd: String(body.destination_24h_usd),
    install_hour_usd: String(body.install_hour_usd),
    install_day_usd: String(body.install_day_usd),
    install_hour_payouts: Number(body.install_hour_payouts),
    install_day_payouts: Number(body.install_day_payouts),
    new_destinations_24h_usd: String(body.new_destinations_24h_usd),
    known_after_days: Number(body.known_after_days),
    defaults: body.defaults === true,
    rates_enabled: body.rates_enabled === true,
    by: textOrNull(body.by),
    at: textOrNull(body.at),
  };
}

/** What the console reads of each operation's answer. */
export const READERS = {
  listAssets: assetPageOf,
  listCoins: coinsOf,
  createCoin: createdCoinOf,
  addEVMNetwork: stagedNetworkOf,
  listRates: ratesOf,
  setRateSourceState: doneOf,
  listBalances: balancesOf,
  getKey: keyOf,
  createPayout: payoutOf,
  getPayout: payoutWaitOf,
  estimatePayoutFee: payoutFeeOf,
  getTreasury: treasuryOf,
  countTreasury: countOf,
  failPayout: doneOf,
  releaseRepeatedPayout: doneOf,
  getPayoutSends: payoutSendsOf,
  setPayoutSends: payoutSendsOf,
  resolveCase: doneOf,
  clearNetworkHalt: doneOf,
  setAssetCapability: doneOf,
  getPayoutApproval: payoutApprovalOf,
  setPayoutApproval: payoutApprovalOf,
  approvePayout: doneOf,
  rejectPayout: doneOf,
  failConsumedNoncePayout: doneOf,
  creditDepositGap: doneOf,
  reviewUnrequestedArrivals: arrivalsReviewOf,
  resolveUnrequestedArrivals: doneOf,
  listTreasuryBindings: treasuryBindingsOf,
  startNetworkOver: reboundOf,
  listWebhookEndpoints: webhookEndpointPageOf,
  registerWebhookEndpoint: webhookEndpointOf,
  updateWebhookEndpoint: webhookEndpointOf,
  disableWebhookEndpoint: doneOf,
  rotateWebhookEndpointSecret: webhookEndpointOf,
  listWebhookDeliveries: webhookDeliveryPageOf,
  replayWebhookDelivery: webhookDeliveryOf,
  getWebhookPrivateAddresses: privateAddressesOf,
  setWebhookPrivateAddresses: privateAddressesOf,
} satisfies Record<Operation, (body: Json) => Body>;

/** The console's refusal: the backend's code and words (and why a Count's position is not settled), else its status. */
export function refusalOf(operation: Operation, status: number, body: Json): Body {
  const error = body?.error;
  if (error === null || typeof error !== "object") return { error: `The backend answered ${status}` };
  const message =
    typeof error.message === "string" && error.message !== "" ? error.message : `The backend answered ${status}`;
  const refusal: Body = { code: typeof error.code === "string" ? error.code : null, message };
  if ("rule" in OPERATIONS[operation] && status === 409 && typeof error.not_settled_reason === "string") {
    refusal.rule = error.not_settled_reason;
  }
  return { error: refusal };
}

// ---- What the console sends ----

/** The backend's CreatePayoutRequest and nothing else: it has additionalProperties: false. The asset's id names its
 * network, and the backend derives the destination's type from the asset. */
export function createPayoutRequest(submission: WithdrawalSubmission) {
  const { address, tag } = submission.destination;
  return {
    asset: submission.asset_id,
    amount: submission.amount,
    destination: tag === null ? { address } : { address, tag },
    ...(submission.fee_policy === null ? {} : { fee_policy: submission.fee_policy }),
    // console:<submission id>: the backend replays a reference at any age, the key for 24 hours only.
    external_id: `console:${submission.submission_id}`,
  };
}

/** The checked command's four fields, as SetRateSourceStateRequest names them. */
/** The backend takes the person from the audit row the door wrote first, and refuses a switch the row does not record. */
export function rateSourceRequest(command: Body, consoleAuditEventId: string) {
  return {
    code: command.coin_code,
    provider: command.provider,
    enabled: command.enabled,
    reason: command.reason,
    console_audit_event_id: consoleAuditEventId,
  };
}

/** Exactly the backend's request: nothing the browser sent rides along. The asset names its network. */
export function countTreasuryRequest(submission: CountSubmission, consoleAuditEventId: string) {
  return {
    asset_id: submission.chain_asset_id,
    position: submission.position,
    expected_gap: submission.expected_gap,
    reason: submission.reason,
    console_audit_event_id: consoleAuditEventId,
  };
}

// ---- The calls ----

type CallOptions = { id?: string; query?: URLSearchParams; body?: unknown; headers?: Record<string, string> };

async function call(operation: Operation, options: CallOptions = {}): Promise<Answer> {
  const { method, path } = OPERATIONS[operation];
  const search = options.query?.toString() ?? "";
  // Each path names one record, whatever its parameter is called.
  const url = `/api/v1${path.replace(/\{[a-z_]+\}/, encodeURIComponent(options.id ?? ""))}${search ? `?${search}` : ""}`;
  const timeout = "slow" in OPERATIONS[operation] ? BACKEND_TIMEOUT_MS.slow : BACKEND_TIMEOUT_MS.default;
  const upstream = await callFiatless(url, method, options.body, options.headers, timeout);
  if (!upstream.ok) return { status: upstream.status, body: { error: upstream.error } };
  const { response } = upstream;
  const payload: Json = await response.json().catch(() => null);
  if (!response.ok) return { status: response.status, body: refusalOf(operation, response.status, payload) };
  try {
    return { status: response.status, body: READERS[operation](payload) };
  } catch {
    return { status: 502, body: { error: "The backend sent an unexpected answer" } };
  }
}

// A read the console's own routes build on: the mapped body, or an error naming why not.
async function bodyOf<T>(answer: Promise<Answer>): Promise<T> {
  const { status, body } = await answer;
  if (status < 200 || status > 299) {
    const { error } = body;
    throw new Error(typeof error === "string" ? error : `the backend answered ${status}`);
  }
  return body as T;
}

export function send(res: express.Response, answer: Answer): void {
  res.status(answer.status).json(answer.body);
}

// The queries the adapter sends; publicApi.test.ts checks each name against its operation's parameters.
export function assetPageQuery(cursor: string): URLSearchParams {
  const query = new URLSearchParams({ limit: "100" });
  if (cursor) query.set("cursor", cursor);
  return query;
}

export const balancesQuery = (networkId: string) => new URLSearchParams({ network: networkId });

export function payoutFeeQuery(question: {
  asset_id: string;
  address: string;
  amount: string;
  fee_policy: string | null;
}) {
  const query = new URLSearchParams({
    asset: question.asset_id,
    destination: question.address,
    amount: question.amount,
  });
  if (question.fee_policy) query.set("fee_policy", question.fee_policy);
  return query;
}

/** Every asset of every network running here, read to its last page. */
export async function runningAssets(): Promise<RunningAsset[]> {
  const assets: RunningAsset[] = [];
  let cursor = "";
  for (let page = 0; page < 100; page += 1) {
    const read = await bodyOf<ReturnType<typeof assetPageOf>>(call("listAssets", { query: assetPageQuery(cursor) }));
    assets.push(...read.assets);
    if (read.next === null) return assets;
    cursor = read.next;
  }
  throw new Error("the asset catalog did not end");
}

export const coins = () => call("listCoins");

// The body is the door's checked command (api/assets.ts COIN_FIELDS), each field CreateCoinRequest's.
export const createCoin = (body: Body) => call("createCoin", { body });

// The body is the door's checked command (api/fiatless.ts BLOCKCHAIN_FIELDS), each field AddEVMNetworkRequest's.
export const addEVMNetwork = (body: Body) => call("addEVMNetwork", { body });

export const rates = () => call("listRates");

export const ownKey = () => call("getKey");

export const setRateSourceState = (command: Body, consoleAuditEventId: string) =>
  call("setRateSourceState", { body: rateSourceRequest(command, consoleAuditEventId) });

export const ledgerBalances = (networkId: string) => call("listBalances", { query: balancesQuery(networkId) });

export const treasury = () => call("getTreasury");

// One fixed path and no caller input: the service key behind it can also queue payouts.
export async function treasuryNetworks(): Promise<TreasuryNetwork[]> {
  return (await bodyOf<{ networks: TreasuryNetwork[] }>(treasury())).networks;
}

// The Idempotency-Key is the submission's id, minted once in the dialog, so a retry of that submission replays it.
export const createPayout = (submission: WithdrawalSubmission) =>
  call("createPayout", {
    body: createPayoutRequest(submission),
    headers: { "Idempotency-Key": submission.submission_id },
  });

// Priced by the network's payout lane as a dry run: nothing is signed or held.
export const estimatePayoutFee = (question: Parameters<typeof payoutFeeQuery>[0]) =>
  call("estimatePayoutFee", { query: payoutFeeQuery(question) });

/** Why a payout waits now, or null when nothing holds it; the backend answers it by its fences' own SQL. */
export async function payoutWaitingReason(withdrawalId: string): Promise<string | null> {
  return (await bodyOf<ReturnType<typeof payoutWaitOf>>(call("getPayout", { id: withdrawalId }))).waiting_reason;
}

export const countTreasury = (submission: CountSubmission, consoleAuditEventId: string) =>
  call("countTreasury", { body: countTreasuryRequest(submission, consoleAuditEventId) });

export const failPayout = (withdrawalId: string, body: Body) => call("failPayout", { id: withdrawalId, body });

export const releaseRepeatedPayout = (withdrawalId: string, body: Body) =>
  call("releaseRepeatedPayout", { id: withdrawalId, body });

export const payoutSends = () => call("getPayoutSends");

export const setPayoutSends = (body: Body) => call("setPayoutSends", { body });

export const resolveCase = (caseId: string, body: Body) => call("resolveCase", { id: caseId, body });

export const clearNetworkHalt = (networkId: string, body: Body) => call("clearNetworkHalt", { id: networkId, body });

export const setAssetCapability = (assetId: string, body: Body) => call("setAssetCapability", { id: assetId, body });

export const payoutApproval = () => call("getPayoutApproval");

export const setPayoutApproval = (body: Body) => call("setPayoutApproval", { body });

export const decidePayout = (withdrawalId: string, approve: boolean, body: Body) =>
  call(approve ? "approvePayout" : "rejectPayout", { id: withdrawalId, body });

export const failConsumedNoncePayout = (withdrawalId: string, body: Body) =>
  call("failConsumedNoncePayout", { id: withdrawalId, body });

export const creditDepositGap = (incidentId: string, body: Body) => call("creditDepositGap", { id: incidentId, body });

export const reviewPaymentArrivals = (transactionId: string) =>
  call("reviewUnrequestedArrivals", { id: transactionId });

export const resolvePaymentArrivals = (transactionId: string, body: Body) =>
  call("resolveUnrequestedArrivals", { id: transactionId, body });

export const treasuryBindings = () => call("listTreasuryBindings");

export const startNetworkOver = (networkId: string, body: Body) => call("startNetworkOver", { id: networkId, body });

// The Webhooks pages: endpoints, deliveries and the private-address setting; each request is built in custom/shared/webhooks.ts.
export const webhookEndpoints = (query: URLSearchParams) => call("listWebhookEndpoints", { query });

export const registerWebhookEndpoint = (body: Body) => call("registerWebhookEndpoint", { body });

export const updateWebhookEndpoint = (endpointId: string, body: Body) =>
  call("updateWebhookEndpoint", { id: endpointId, body });

export const disableWebhookEndpoint = (endpointId: string) => call("disableWebhookEndpoint", { id: endpointId });

export const rotateWebhookEndpointSecret = (endpointId: string) =>
  call("rotateWebhookEndpointSecret", { id: endpointId });

export const webhookDeliveries = (query: URLSearchParams) => call("listWebhookDeliveries", { query });

export const replayWebhookDelivery = (deliveryId: string) => call("replayWebhookDelivery", { id: deliveryId });

export const webhookPrivateAddresses = () => call("getWebhookPrivateAddresses");

export const setWebhookPrivateAddresses = (body: Body) => call("setWebhookPrivateAddresses", { body });
