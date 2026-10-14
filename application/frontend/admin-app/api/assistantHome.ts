// The assistant's read of Home: the page's own SQL and rows, exact amounts, and no address.
import type { IAdminForth } from "adminforth";
import { isAssistantTurn } from "../assistant.js";
import { sessionCan } from "../permissions.js";
import { homeBalanceRows, waited, type ArrivingRow, type TreasuryRow } from "../custom/homeBalances.js";
import { NOT_SETTLED, type TreasuryNetwork } from "../custom/treasuryCount.js";
import { PAYOUT_FAILURE_CODES } from "../custom/withdrawalState.js";
import { callFiatless } from "./fiatless.js";
import { ARRIVING_SQL, ATTENTION_SQL, TREASURY_SQL } from "./overview.js";
import { OPEN_INCIDENTS_SQL } from "./treasuryIncidents.js";

export const HOME_TOOL_PATH = "/assistant/home_overview";
const BALANCES_KEY = "custom:balances.read";
const PAYOUTS_KEY = "withdrawals:list";
const ATTENTION_LIMIT = 50;
const NOT_A_TURN = "Only an assistant turn may call this tool.";
const UNAVAILABLE = "The Home figures are unavailable.";
const UNRECOGNISED = "Not settled (unrecognised reason)";

type Row = Record<string, unknown>;
type AttentionRow = {
  id: string;
  chain_asset_id: string;
  status: string;
  failure_code: string | null;
  amount: string;
  waiting_since: string | Date | null;
  chain_name: string | null;
  network: string | null;
};
type IncidentRow = {
  id: string;
  chain_name: string | null;
  network: string | null;
  symbol: string | null;
  amount: string;
  kind: string;
  detected_at: string | Date;
};

// The backend's gap states and transfer refusals (treasurycustody/overview.go).
const GAP_STATES = ["none", "countable", "negative", "not_read", "not_settled"];
const TRANSFER_REFUSALS = ["token_refuses_the_treasury", "node_refuses_the_transfer"];

const AMOUNT = { type: ["string", "null"], pattern: "^-?[0-9]+(\\.[0-9]+)?$" };
const CODE = { type: ["string", "null"], pattern: "^[a-z0-9_]{1,64}$" };
const TEXT = { type: ["string", "null"], maxLength: 200 };
// No address format fits in 16 characters, so neither a symbol nor a label's word of this shape can carry one.
const SYMBOL_PATTERN = "^[A-Za-z0-9.+_-]{1,16}$";
const LABEL_PATTERN = "^[A-Za-z0-9.+_-]{1,16}( [A-Za-z0-9.+_-]{1,16}){0,4}$";
const LABEL_LENGTH = 64;
const SYMBOL = { type: ["string", "null"], pattern: SYMBOL_PATTERN };
const LABEL = { type: ["string", "null"], maxLength: LABEL_LENGTH, pattern: LABEL_PATTERN };
// Home's own wording or the fixed fallback: a reason Home does not know never leaves as text.
const GAP_REASON = { type: ["string", "null"], enum: [...Object.values(NOT_SETTLED).map((words) => words.text), UNRECOGNISED, null] };
const oneOf = (values: string[]) => ({ type: ["string", "null"], enum: [...values, null] });

// A value off the list leaves as null: pattern-shaped text can still be an address.
const listed = (values: string[], value: unknown): string | null =>
  typeof value === "string" && values.includes(value) ? value : null;
// A token's symbol comes from its own contract; the label only from the database, never the backend's name.
const symbolText = (value: unknown): string | null =>
  typeof value === "string" && new RegExp(SYMBOL_PATTERN).test(value) ? value : null;
function labelText(name: unknown, network: unknown): string | null {
  const label = [name, network].filter(Boolean).join(" ");
  return label.length <= LABEL_LENGTH && new RegExp(LABEL_PATTERN).test(label) ? label : null;
}
const object = (properties: Record<string, unknown>, type: string | string[] = "object") =>
  ({ type, additionalProperties: false, required: Object.keys(properties), properties });

// Nothing outside these fields can leave, an address included.
const HOME_RESPONSE_SCHEMA = object({
  assets: {
    type: "array",
    items: object({
      symbol: SYMBOL,
      network: LABEL,
      on_chain: AMOUNT,
      on_chain_partial: { type: "boolean" },
      staked: AMOUNT,
      ledger: object({ confirmed: AMOUNT, held: AMOUNT, available: AMOUNT }, ["object", "null"]),
      ready_to_pay_out: AMOUNT,
      transfer_refusal: oneOf(TRANSFER_REFUSALS),
      transfer_refused_since: TEXT,
      arriving: AMOUNT,
      gap_state: oneOf(GAP_STATES),
      gap: AMOUNT,
      gap_reason_code: CODE,
      gap_reason: GAP_REASON,
    }),
  },
  attention: {
    type: ["array", "null"],
    items: object({
      id: TEXT,
      amount: AMOUNT,
      symbol: SYMBOL,
      network: LABEL,
      status: CODE,
      failure_code: oneOf(PAYOUT_FAILURE_CODES),
      waiting_since: TEXT,
      waited: TEXT,
    }),
  },
  attention_total: { type: ["integer", "null"] },
  incidents: {
    type: ["array", "null"],
    items: object({ id: TEXT, amount: AMOUNT, symbol: SYMBOL, network: LABEL, kind: CODE, detected_at: TEXT }),
  },
});

const DESCRIPTION =
  "Home's figures as the page shows them: per asset and network what is on chain, staked, the ledger, ready to pay out " +
  "and the refusal that holds it at 0, arriving and the gap, plus the payouts and open treasury incidents that need attention. " +
  "Amounts are exact decimal strings in the asset's units; " +
  "null is unknown, never zero. Takes no input.";

// Only a reason Home's table knows leaves, as its code and its wording; anything else could carry an address.
function notSettledReason(reason: unknown): { code: string | null; text: string } {
  return typeof reason === "string" && Object.hasOwn(NOT_SETTLED, reason)
    ? { code: reason, text: NOT_SETTLED[reason].text }
    : { code: null, text: UNRECOGNISED };
}

function failed(what: string, error: unknown) {
  console.error(`assistant ${what} read failed: ${error instanceof Error ? error.message : String(error)}`);
}

// One fixed path and no model input: the service key behind callFiatless can also queue payouts.
async function treasuryNetworks(): Promise<TreasuryNetwork[]> {
  const upstream = await callFiatless("/api/v1/admin/treasury", "GET");
  if (!upstream.ok) throw new Error(upstream.error);
  if (!upstream.response.ok) throw new Error(`the backend answered ${upstream.response.status}`);
  const { networks } = (await upstream.response.json()) as { networks?: unknown };
  if (!Array.isArray(networks)) throw new Error("the backend listed no networks");
  return networks as TreasuryNetwork[];
}

function homeOverview(
  networks: TreasuryNetwork[],
  treasuries: TreasuryRow[],
  arriving: ArrivingRow[] | null,
  attention: AttentionRow[] | null,
  incidents: IncidentRow[] | null,
  now: number,
) {
  const rows = homeBalanceRows(networks, treasuries, arriving, [], now);
  const assets = new Map(networks.flatMap((network) => network.assets.map((asset) => [asset.asset_id, asset] as const)));
  const labels = new Map(treasuries.map((row) => [row.blockchain_id, labelText(row.chain_name, row.network)]));
  const symbolOf = (assetId: string) => symbolText(rows.find((row) => row.key === assetId)?.symbol);
  return {
    assets: rows.map((row) => {
      const asset = assets.get(row.key);
      const reason = asset?.gap_state === "not_settled" ? notSettledReason(asset.not_settled_reason) : null;
      const refusal = listed(TRANSFER_REFUSALS, asset?.transfer_refusal?.code);
      const refusedAt = new Date(String(asset?.transfer_refusal?.since));
      return {
        symbol: symbolText(row.symbol),
        network: labels.get(row.networkId) ?? null,
        on_chain: row.onChain,
        on_chain_partial: row.partial,
        staked: asset?.custody?.staked ?? null,
        ledger: asset ? { confirmed: asset.ledger.confirmed, held: asset.ledger.held, available: asset.ledger.available } : null,
        ready_to_pay_out: row.ready,
        transfer_refusal: refusal,
        transfer_refused_since: refusal && !Number.isNaN(refusedAt.getTime()) ? refusedAt.toISOString() : null,
        arriving: row.arriving,
        gap_state: listed(GAP_STATES, asset?.gap_state),
        gap: asset?.gap ?? null,
        gap_reason_code: reason?.code ?? null,
        gap_reason: reason?.text ?? null,
      };
    }),
    // Longest waiting first, as on Home; the rest are on the Payouts page.
    attention: attention?.slice(0, ATTENTION_LIMIT).map((item) => {
      const since = item.waiting_since === null ? null : new Date(item.waiting_since).toISOString();
      return {
        id: item.id,
        amount: item.amount,
        symbol: symbolOf(item.chain_asset_id),
        network: labelText(item.chain_name, item.network),
        status: item.status,
        failure_code: listed(PAYOUT_FAILURE_CODES, item.failure_code),
        waiting_since: since,
        waited: waited(since, now),
      };
    }) ?? null,
    attention_total: attention?.length ?? null,
    incidents: incidents?.map((incident) => ({
      id: incident.id,
      amount: incident.amount,
      symbol: symbolText(incident.symbol),
      network: labelText(incident.chain_name, incident.network),
      kind: incident.kind,
      detected_at: new Date(incident.detected_at).toISOString(),
    })) ?? null,
  };
}

export function registerAssistantHomeTool(admin: IAdminForth): void {
  const query = async (sql: string, params: unknown[] = []): Promise<Row[]> =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows;
  // As on Home: a part that cannot be read is unknown, and the balances still answer.
  const optional = (what: string, sql: string, params?: unknown[]) =>
    query(sql, params).catch((error: unknown) => { failed(what, error); return null; });

  admin.express.endpoint({
    method: "GET",
    path: HOME_TOOL_PATH,
    description: DESCRIPTION,
    request_schema: { type: "object", properties: {}, additionalProperties: false },
    response_schema: HOME_RESPONSE_SCHEMA,
    // The HTTP route runs this unwrapped, so the turn marker is checked here too.
    handler: async ({ adminUser, response }) => {
      const refusal = !isAssistantTurn(adminUser)
        ? NOT_A_TURN
        : sessionCan(adminUser, BALANCES_KEY) ? null : `Your role does not hold ${BALANCES_KEY}`;
      if (refusal) {
        response.setStatus(403, refusal);
        return { error: refusal };
      }
      try {
        const [networks, treasuries, arriving, attention, incidents] = await Promise.all([
          treasuryNetworks(),
          query(TREASURY_SQL),
          optional("arriving", ARRIVING_SQL),
          sessionCan(adminUser, PAYOUTS_KEY) ? optional("attention", ATTENTION_SQL) : null,
          // A null network is the incidents route's "every network".
          optional("treasury incidents", OPEN_INCIDENTS_SQL, [null]),
        ]);
        return homeOverview(
          networks,
          treasuries as TreasuryRow[],
          arriving as ArrivingRow[] | null,
          attention as AttentionRow[] | null,
          incidents as IncidentRow[] | null,
          Date.now(),
        );
      } catch (error: unknown) {
        failed("home overview", error);
        response.setStatus(503, UNAVAILABLE);
        return { error: UNAVAILABLE };
      }
    },
  });
}
