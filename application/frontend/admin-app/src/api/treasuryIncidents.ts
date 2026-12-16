import express from "express";
import AdminForth from "adminforth";
import { actorOf } from "../consoleAudit.js";
import { readableText } from "../../custom/shared/treasuryCount.js";
import { sessionCan } from "../permissions.js";
import { RELEASE_PAYOUT_DOOR } from "../../custom/shared/consoleDoors.js";
import { isUuid } from "./fiatless.js";
import { refused, route } from "./route.js";
import { reasonOf } from "../logSafe.js";

// A case list's ?state: open by default.
export const CASE_STATES = ["open", "closed", "all"] as const;
export type CaseState = (typeof CASE_STATES)[number];
export const caseState = (value: unknown): CaseState | null =>
  value === undefined ? "open" : (CASE_STATES.find((state) => state === value) ?? null);

// Who closed a case is a person's email: only a role that reads the audit trail sees it.
export const ACTOR_KEY = "audit_events:list";

// The assistant's open incidents. Symbol via the linked movement, keyed by its transaction.
// ponytail: newest 100 incidents in both reads; page them if an incident storm ever outgrows that.
export const OPEN_INCIDENTS_SQL = `
  SELECT i.id,
         i.blockchain_id,
         chain.name           AS chain_name,
         chain.network,
         i.wallet_id,
         i.chain_asset_id,
         i.chain_transaction_id,
         tx.tx_hash,
         (SELECT movement.symbol
            FROM public.wallet_transactions AS movement
           WHERE movement.wallet_id = i.wallet_id
             AND movement.chain_asset_id = i.chain_asset_id
             AND movement.chain_transaction_id = i.chain_transaction_id
           LIMIT 1)           AS symbol,
         i.amount::text       AS amount,
         i.kind,
         i.detected_at
    FROM public.treasury_incidents AS i
    JOIN public.blockchains AS chain ON chain.id = i.blockchain_id
    JOIN public.chain_transactions AS tx ON tx.id = i.chain_transaction_id
   WHERE i.acknowledged_at IS NULL
     AND ($1::uuid IS NULL OR i.blockchain_id = $1::uuid)
   ORDER BY i.detected_at DESC, i.id
   LIMIT 100
`;

// The route's read: $2 open, closed or all, and $3 false withholds the acknowledger.
export const INCIDENTS_SQL = `
  SELECT i.id,
         i.blockchain_id,
         chain.name           AS chain_name,
         chain.network,
         i.wallet_id,
         i.chain_asset_id,
         i.chain_transaction_id,
         tx.tx_hash,
         tx.inclusion_position::text AS block,
         (SELECT movement.symbol
            FROM public.wallet_transactions AS movement
           WHERE movement.wallet_id = i.wallet_id
             AND movement.chain_asset_id = i.chain_asset_id
             AND movement.chain_transaction_id = i.chain_transaction_id
           LIMIT 1)           AS symbol,
         i.amount::text       AS amount,
         i.kind,
         i.detected_at,
         i.acknowledged_at,
         CASE WHEN $3::boolean THEN i.acknowledged_by END AS acknowledged_by,
         i.acknowledgement_reason AS reason
    FROM public.treasury_incidents AS i
    JOIN public.blockchains AS chain ON chain.id = i.blockchain_id
    JOIN public.chain_transactions AS tx ON tx.id = i.chain_transaction_id
   WHERE ($2::text = 'all' OR ($2::text = 'open') = (i.acknowledged_at IS NULL))
     AND ($1::uuid IS NULL OR i.blockchain_id = $1::uuid)
   ORDER BY i.detected_at DESC, i.id
   LIMIT 100
`;

// $4: the person's answer that the transfer paid no payout, which ends the hold it puts on payouts it pays exactly.
const ACKNOWLEDGE_SQL = `
  UPDATE public.treasury_incidents
     SET acknowledged_at = clock_timestamp(),
         acknowledged_by = $2,
         acknowledgement_reason = $3,
         paid_no_payout = $4
   WHERE id = $1
     AND acknowledged_at IS NULL
  RETURNING id, acknowledged_at, acknowledged_by, acknowledgement_reason, paid_no_payout
`;

// ck_treasury_incidents_paid_no_payout: only an outside transfer can be answered no; a landed payout's is a payout.
const CHECK_VIOLATION = "23514";

const REASON_LIMIT = 200;

/**
 * The backend's reason rule (ops' printableText): trimmed, 1 to 200 characters (code points, not UTF-16 units), each a
 * letter, mark, number, punctuation, symbol or space (no control or format character such as a bidi override, no line
 * or paragraph separator, nothing unassigned, no lone surrogate), and at least one a reader can see; else null.
 */
export function acknowledgementReason(value: unknown): string | null {
  const reason = typeof value === "string" ? value.trim() : "";
  return reason !== "" && [...reason].length <= REASON_LIMIT && readableText(reason) ? reason : null;
}

export function initTreasuryIncidentsApi(app: express.Application, admin: AdminForth) {
  const client = () => admin.resource("wallets").dataConnector.client;
  // DB errors can name columns and roles: log the cause, answer with a state.
  const unavailable = (res: express.Response, error: unknown) => {
    console.error(`treasury incidents query failed: ${reasonOf(error)}`);
    res.status(503).json({ error: "Treasury incidents are unavailable" });
  };

  route(app, admin, {
    method: "get",
    path: "/treasury-incidents",
    key: "custom:balances.read",
    parse: (req) => {
      const networkId = req.query.network_id;
      if (networkId !== undefined && !isUuid(networkId)) return refused("Not a network id");
      const state = caseState(req.query.state);
      return state === null
        ? refused("State must be open, closed or all")
        : { ok: true, value: { networkId: networkId ?? null, state } };
    },
    handle: async ({ req, res, value }) => {
      try {
        const { rows } = await client().query(INCIDENTS_SQL, [
          value.networkId,
          value.state,
          sessionCan(req.adminUser, ACTOR_KEY),
        ]);
        res.json({ incidents: rows });
      } catch (error: unknown) {
        unavailable(res, error);
      }
    },
  });

  // Audit first, as at every console door; the WHERE lets only an open incident be acknowledged. Answering that the
  // transfer paid no payout sends the payouts it held, as the release door does, so it takes that door's key too.
  route(app, admin, {
    method: "post",
    path: "/treasury-incidents/:id/acknowledge",
    key: "custom:treasury_incidents.acknowledge",
    parse: (req) => {
      if (!isUuid(req.params.id)) return refused("Not an incident id");
      const reason = acknowledgementReason(req.body?.reason);
      if (reason === null) return refused(`A reason is required: 1 to ${REASON_LIMIT} printable characters`);
      const answer = req.body?.paid_no_payout ?? false;
      if (typeof answer !== "boolean") return refused("paid_no_payout is true or left out");
      if (answer && !sessionCan(req.adminUser, RELEASE_PAYOUT_DOOR))
        return refused(`Your role does not hold ${RELEASE_PAYOUT_DOOR}`, 403);
      return { ok: true, value: { id: req.params.id, reason, paidNoPayout: answer } };
    },
    audit: ({ id, reason, paidNoPayout }) => ({
      action: "treasury_incidents.acknowledge",
      targetType: "treasury_incident",
      targetId: id,
      after: { acknowledgement_reason: reason, paid_no_payout: paidNoPayout },
    }),
    handle: async ({ req, res, value }) => {
      try {
        const { rows } = await client().query(ACKNOWLEDGE_SQL, [
          value.id,
          actorOf(req.adminUser),
          value.reason,
          value.paidNoPayout,
        ]);
        if (rows.length === 0) {
          res.status(409).json({ error: "This incident is already acknowledged, or does not exist" });
          return;
        }
        res.json({ incident: rows[0] });
      } catch (error: unknown) {
        if ((error as { code?: unknown } | null)?.code === CHECK_VIOLATION) {
          res.status(409).json({ error: "This transfer is a payout's own, so it cannot be answered no" });
          return;
        }
        unavailable(res, error);
      }
    },
  });
}
