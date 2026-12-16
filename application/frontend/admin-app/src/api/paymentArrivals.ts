import express from "express";
import AdminForth from "adminforth";
import {
  parsePaymentArrivalsDecision,
  paymentArrivalsAttestation,
  toPaymentArrivalsRequest,
} from "../../custom/shared/paymentArrivals.js";
import { sessionCan } from "../permissions.js";
import { isUuid } from "./fiatless.js";
import { resolvePaymentArrivals, reviewPaymentArrivals, send } from "./publicApi.js";
import { refused, route } from "./route.js";
import { ACTOR_KEY, caseState } from "./treasuryIncidents.js";
import { reasonOf } from "../logSafe.js";

// Each payment's arrivals of an asset, closed ones per decision: $1 open, closed or all, $2 a network or every one, $3
// false withholds the decider. A share is one customer address's; no address leaves this read. Assets by their coin.
// ponytail: newest 100; page it if arrivals ever outgrow that.
export const ARRIVALS_SQL = `
  SELECT listed.transaction_id, listed.tx_hash, listed.blockchain_id, listed.chain_name, listed.network,
         listed.chain_asset_id, listed.symbol, listed.amount, listed.addresses,
         ARRAY(SELECT DISTINCT asked.symbol
                 FROM public.deposit_wallet_accepted_assets AS requested
                 JOIN public.chain_asset_symbols AS asked ON asked.chain_asset_id = requested.chain_asset_id
                WHERE requested.deposit_wallet_id = ANY (listed.wallets)
                ORDER BY 1) AS asked_for,
         listed.first_seen, listed.status, listed.decided_by, listed.reason, listed.closed_at
    FROM (
      SELECT payment.id                AS transaction_id,
             payment.tx_hash,
             payment.blockchain_id,
             chain.name                AS chain_name,
             chain.network,
             incident.chain_asset_id,
             asset.symbol,
             sum(share.amount)::text   AS amount,
             count(*)::int             AS addresses,
             array_agg(incident.deposit_wallet_id) AS wallets,
             payment.created_at        AS first_seen,
             incident.status,
             CASE WHEN $3::boolean THEN incident.decided_by END AS decided_by,
             incident.decision_reason  AS reason,
             max(incident.closed_at)   AS closed_at
        FROM public.unrequested_arrival_payments AS share
        JOIN public.unrequested_arrival_incidents AS incident ON incident.id = share.incident_id
        JOIN public.chain_transactions AS payment ON payment.id = share.chain_transaction_id
        JOIN public.blockchains AS chain ON chain.id = payment.blockchain_id
        JOIN public.chain_asset_symbols AS asset ON asset.chain_asset_id = incident.chain_asset_id
       WHERE ($1::text = 'all' OR ($1::text = 'open') = (incident.status = 'open'))
         AND ($2::uuid IS NULL OR incident.blockchain_id = $2::uuid)
       GROUP BY payment.id, chain.name, chain.network, incident.chain_asset_id, asset.symbol, incident.status,
                incident.decided_by, incident.decision_reason, incident.audit_event_id
       ORDER BY payment.created_at DESC, payment.id, incident.chain_asset_id, incident.audit_event_id
       LIMIT 100) AS listed
   ORDER BY listed.first_seen DESC, listed.transaction_id, listed.chain_asset_id, listed.status, listed.closed_at
`;

// The review is the door's own read; the backend takes the person from the audit row and decides only what it records.
export function initPaymentArrivalsApi(app: express.Application, admin: AdminForth) {
  const client = () => admin.resource("chain_transactions").dataConnector.client;

  route(app, admin, {
    method: "get",
    path: "/unrequested-arrivals",
    key: "chain_transactions:list",
    parse: (req) => {
      const state = caseState(req.query.state);
      if (state === null) return refused("State must be open, closed or all");
      const networkId = req.query.network_id;
      if (networkId !== undefined && !isUuid(networkId)) return refused("Not a network id");
      return { ok: true, value: { state, networkId: networkId ?? null } };
    },
    handle: async ({ req, res, value }) => {
      try {
        const { rows } = await client().query(ARRIVALS_SQL, [
          value.state,
          value.networkId,
          sessionCan(req.adminUser, ACTOR_KEY),
        ]);
        res.json({ arrivals: rows });
      } catch (error: unknown) {
        // DB errors can name columns and roles: log the cause, answer with a state.
        console.error(`arrivals query failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "Arrivals are unavailable" });
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/transactions/:transactionId/unrequested-arrivals",
    key: "custom:unrequested_arrivals.decide",
    parse: (req) => {
      const transactionId = req.params?.transactionId;
      return isUuid(transactionId)
        ? { ok: true, value: transactionId.toLowerCase() }
        : refused("A transaction id is required");
    },
    handle: async ({ res, value }) => send(res, await reviewPaymentArrivals(value)),
  });

  route(app, admin, {
    method: "post",
    path: "/transactions/:transactionId/unrequested-arrivals",
    key: "custom:unrequested_arrivals.decide",
    parse: (req) => parsePaymentArrivalsDecision(req.params?.transactionId, req.body),
    audit: (decision) => ({
      action: "unrequested_arrivals.decide",
      targetType: "chain_transaction",
      targetId: decision.transaction_id,
      after: paymentArrivalsAttestation(decision),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await resolvePaymentArrivals(value.transaction_id, toPaymentArrivalsRequest(value, auditEventId))),
  });
}
