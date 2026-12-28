import { AdminForthDataTypes, AdminForthFilterOperators } from "adminforth";
import type {
  AdminForthResourceInput,
  AfterDataSourceResponseFunction,
  BeforeDataSourceRequestFunction,
} from "adminforth";
import { foreignKeyOf } from "../../custom/shared/addressDisplay.js";
import { actorColumn, sensitiveColumn } from "../permissions.js";
import { annotateNetworks } from "./networkFence.js";
import { annotateUsdRates } from "./usdRates.js";
import { payoutSends } from "../api/publicApi.js";
import { reasonOf } from "../logSafe.js";

// A sweep or a gas top-up is an internal move, never a payout: ANDed to whatever the request filters on, list or show.
export const payoutsOnly: BeforeDataSourceRequestFunction = async ({ query }) => {
  const asked: unknown = query.filters;
  query.filters = [
    ...(Array.isArray(asked) ? asked : asked ? [asked] : []),
    { field: "kind", operator: AdminForthFilterOperators.EQ, value: "payout" },
  ];
  return { ok: true };
};

// The block and the fee of each payout's transaction, whether a reorg took it (off_chain) or ran it again as a failure
// (undone is either), and whether the one a reorg took is not the payout's own: that one may land again.
export const EVIDENCE_SQL = `
  SELECT w.id::text AS withdrawal_id,
         tx.inclusion_position::text AS block,
         tx.fee::text AS fee,
         tx.state = 'reverted' OR EXISTS (
             SELECT 1 FROM public.treasury_incidents AS incident
              WHERE incident.chain_transaction_id = tx.id AND incident.kind = 'confirmed_payout_failed') AS undone,
         tx.state = 'reverted' AS off_chain,
         tx.state = 'reverted' AND NOT EXISTS (
             SELECT 1 FROM public.signed_transaction_intents AS signed
              WHERE signed.withdrawal_id = w.id AND signed.tx_hash = tx.tx_hash) AS payment_reorged
    FROM public.withdrawals AS w
    LEFT JOIN public.chain_transactions AS tx ON tx.id = w.chain_transaction_id
   WHERE w.id = ANY($1::uuid[]) AND w.kind = 'payout'`;

// A Tron or EVM lane names a payout the treasury cannot fund once per asset, never on the payout
// (sqlfrag.TreasuryShort): above what it can fund, within what the ledger covers, read in the last 5 minutes.
export const TREASURY_SHORT_SQL = `
  SELECT w.id::text AS withdrawal_id
    FROM public.withdrawals AS w
    JOIN public.treasury_payout_headroom AS headroom
      ON headroom.blockchain_id = w.blockchain_id AND headroom.chain_asset_id = w.chain_asset_id
   WHERE w.id = ANY($1::uuid[]) AND w.kind = 'payout' AND w.status = 'queued'
     AND w.amount > headroom.fundable AND w.amount <= headroom.covered
     AND headroom.read_at > clock_timestamp() - interval '5 minutes'`;

// A case of a sweep, a gas top-up or a held payment's send says so (Cases' tag): only the kind and the held payment's id
// leave, under the case's own gate.
export const MOVE_KIND_SQL = `
  SELECT w.id::text AS withdrawal_id, CASE WHEN w.payment_hold_id IS NULL THEN w.kind ELSE 'held_payment' END AS kind,
         w.payment_hold_id::text AS payment_hold_id
    FROM public.withdrawals AS w
   WHERE w.id = ANY($1::uuid[]) AND w.kind <> 'payout'`;

export const annotateMoveKinds: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  const ids = [...new Set(rows.map((row) => foreignKeyOf(row, "withdrawal_id")).filter((id): id is string => !!id))];
  if (ids.length === 0) return { ok: true };
  try {
    const moves = await adminforth.resource("withdrawals").dataConnector.client.query(MOVE_KIND_SQL, [ids]);
    const kinds = new Map<string, { kind: string; payment_hold_id?: string | null }>(
      moves.rows.map((move: { withdrawal_id: string; kind: string }) => [move.withdrawal_id, move]),
    );
    for (const row of rows) {
      const move = kinds.get(foreignKeyOf(row, "withdrawal_id") ?? "");
      row._move_kind = move?.kind ?? null;
      row._payment_hold_id = move?.payment_hold_id ?? null;
    }
  } catch (error: unknown) {
    // Fails closed: without the read a sweep's case would read as a payout's.
    console.error(`case kind read failed: ${reasonOf(error)}`);
    return { ok: false, error: "Case kinds are unavailable" };
  }
  return { ok: true };
};

// Every asset's coin symbol (a view): the balance view names only assets some wallet holds, so a payout
// of any other asset lost its unit. The console role has no grant on chain_assets.
export const SYMBOL_SQL = `
  SELECT chain_asset_id AS id, symbol FROM public.chain_asset_symbols
   WHERE chain_asset_id = ANY($1::uuid[])`;

// A fee is paid in the network's own coin, whatever the payout's asset.
export const FEE_SYMBOL_SQL = `SELECT id::text AS id, symbol FROM public.blockchains WHERE id = ANY($1::uuid[])`;

const annotate: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  if (rows.length === 0) return { ok: true };
  const client = adminforth.resource("withdrawals").dataConnector.client;
  // Fails closed: without it a payout that paid a fee would read as one that paid none.
  let evidence: Map<string, Record<string, unknown>>;
  try {
    const result = await client.query(EVIDENCE_SQL, [rows.map((row) => String(row.id))]);
    evidence = new Map(
      result.rows
        .filter((row: Record<string, unknown>) => typeof row.withdrawal_id === "string")
        .map((row: Record<string, unknown>) => [row.withdrawal_id as string, row]),
    );
  } catch (error: unknown) {
    console.error(`payout transaction read failed: ${reasonOf(error)}`);
    return { ok: false, error: "Payout transactions are unavailable" };
  }
  for (const row of rows) {
    const found = evidence.get(String(row.id));
    row._block = found?.block ?? null;
    row._fee = found?.fee ?? null;
    row._undone = found?.undone === true;
    row._off_chain = found?.off_chain === true;
    row._payment_reorged = found?.payment_reorged === true;
  }
  try {
    const short = await client.query(TREASURY_SHORT_SQL, [rows.map((row) => String(row.id))]);
    const ids = new Set(short.rows.map((row: { withdrawal_id: string }) => row.withdrawal_id));
    for (const row of rows) row._treasury_short = ids.has(String(row.id));
  } catch (error: unknown) {
    // Only why a payout waits: its status stands without it.
    console.error(`held payout read failed: ${reasonOf(error)}`);
  }
  // An operator holding every send: each queued payout says so; unread, it says why it waits as before.
  if (rows.some((row) => row.status === "queued")) {
    const sends = await payoutSends().catch(() => null);
    const held = sends?.status === 200 && sends.body.held === true;
    for (const row of rows) row._sends_held = held && row.status === "queued";
  }
  try {
    await annotateNetworks(rows, adminforth);
    const assets = await client.query(SYMBOL_SQL, [
      [...new Set(rows.map((row) => row.chain_asset_id).filter((id) => typeof id === "string"))],
    ]);
    const symbolByAsset = new Map<string, string>(
      assets.rows.map((asset: { id: string; symbol: string }) => [asset.id, asset.symbol]),
    );
    for (const row of rows) row._asset_symbol = symbolByAsset.get(String(row.chain_asset_id)) ?? null;
    const networks = await client.query(FEE_SYMBOL_SQL, [
      [...new Set(rows.map((row) => foreignKeyOf(row, "blockchain_id")).filter(Boolean))],
    ]);
    const coinByNetwork = new Map<string, string>(
      networks.rows.map((network: { id: string; symbol: string }) => [network.id, network.symbol]),
    );
    for (const row of rows) row._fee_symbol = coinByNetwork.get(String(foreignKeyOf(row, "blockchain_id"))) ?? null;
  } catch (error: unknown) {
    // DB errors can name columns and roles: log the cause; the operator just gets plain hashes.
    console.error(`payout explorer links unavailable: ${reasonOf(error)}`);
  }
  await annotateUsdRates(rows, adminforth, "withdrawals");
  return { ok: true };
};

const showOnly = { show: true, list: false, filter: false };

// The console's DB role may only SELECT withdrawals; the action flags below are only UI.
export default {
  dataSource: "maindb",
  table: "withdrawals",
  resourceId: "withdrawals",
  label: "Payouts",
  recordLabel: (r) => `${r.id}`,
  options: {
    // Payouts are queued through NewPayout.vue's audited route, never a resource create; Payouts.vue draws the list.
    allowedActions: { edit: false, delete: false, create: false },
    defaultSort: { columnName: "created_at", direction: "desc" },
  },
  hooks: {
    list: { beforeDatasourceRequest: payoutsOnly, afterDatasourceResponse: annotate },
    show: { beforeDatasourceRequest: payoutsOnly, afterDatasourceResponse: annotate },
  },
  columns: [
    { name: "created_at", label: "Created", type: AdminForthDataTypes.DATETIME },
    // Read by the fence alone.
    { name: "kind", type: AdminForthDataTypes.STRING, showIn: { all: false } },
    {
      name: "id",
      label: "Payout ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      // STRING, never DECIMAL: AdminForth's ValueRenderer parseFloats decimals, so 1 wei would read 1e-18.
      name: "amount",
      label: "Amount",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: false },
    },
    {
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "destination_address",
      label: "Destination",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("withdrawals", "destination_address"),
    },
    // The merchant's own reference, so a payout is found by it.
    { name: "external_id", label: "Reference", type: AdminForthDataTypes.STRING },
    {
      name: "status",
      label: "Status",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: "needs_approval", label: "To approve" },
        { value: "queued", label: "Queued" },
        { value: "signing", label: "Signing" },
        { value: "broadcast", label: "Sent" },
        { value: "confirming", label: "Confirming" },
        { value: "confirmed", label: "Confirmed" },
        { value: "failed", label: "Failed" },
      ],
    },
    {
      name: "destination_tag",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("withdrawals", "destination_tag", { list: false, filter: false }),
    },
    // The detail page and the status cell read these; the list shows none of them.
    ...[
      "chain_asset_id",
      "chain_transaction_id",
      "tx_hash",
      "fee_policy",
      "requested_by",
      "attempt_count",
      "max_attempts",
      "failure_code",
    ].map((name) => ({ name, type: AdminForthDataTypes.STRING, showIn: showOnly })),
    ...["failure_message", "last_error", "approval_reason"].map((name) => ({
      name,
      type: AdminForthDataTypes.TEXT,
      showIn: showOnly,
    })),
    // Who approved a held payout: a person, shown as the audit log shows people.
    { name: "approved_by", type: AdminForthDataTypes.STRING, ...actorColumn() },
    ...["last_attempt_at", "next_attempt_at", "broadcast_at", "completed_at", "approved_at"].map((name) => ({
      name,
      type: AdminForthDataTypes.DATETIME,
      showIn: showOnly,
    })),
  ],
} as AdminForthResourceInput;
