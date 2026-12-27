import express from "express";
import AdminForth from "adminforth";
import {
  DEPOSIT_GAP_CREDIT_DOOR,
  depositGapCreditAttestation,
  parseDepositGapCredit,
  parseGapCreditReversal,
  toDepositGapCreditRequest,
} from "../../custom/shared/depositGapCredit.js";
import { doorRequest } from "../../custom/shared/consoleDoors.js";
import { isUuid } from "./fiatless.js";
import { creditDepositGap, reverseGapCredit, send } from "./publicApi.js";
import { refused, route } from "./route.js";
import { reasonOf } from "../logSafe.js";

// What moved the money where the ledger counts more at a customer address (a view), the credit nearest the excess first,
// and what left it in no recorded transaction. No address.
export const OUTFLOW_SQL = `
  SELECT credit_id, credit_amount::text AS credit_amount, credit_tx_hash, credited_at, gap_after::text AS gap_after,
         tx_hash, block_position::text AS block, block_time, lost::text AS lost
    FROM public.deposit_gap_outflows
   WHERE deposit_gap_id = $1
   ORDER BY abs(gap_after), credited_at
`;

export type Outflow = {
  kind: "counted_twice" | "spent_outside" | "ledger_counts_more";
  tx_hash: string | null;
  block: string | null;
  // The block's time as the driver reads it (a Date, sent as ISO text).
  time: unknown;
  // What left the address in no recorded transaction, by its readings; null when nothing did.
  lost: string | null;
  credits: Record<string, unknown>[];
};

// A spend the ledger never debited first: the door takes no credit back beside one. Then a credit that is the excess
// itself, recorded again, unless money left by the readings; any other credit may still cover it.
export function outflowOf(rows: Record<string, unknown>[]): Outflow {
  const text = (value: unknown) => (typeof value === "string" && value !== "" ? value : null);
  const [first] = rows;
  const lost = first.lost === "0" ? null : text(first.lost);
  const spent = text(first.tx_hash);
  if (spent)
    return {
      kind: "spent_outside",
      tx_hash: spent,
      block: text(first.block),
      time: first.block_time ?? null,
      lost,
      credits: [],
    };
  const twice = first.gap_after === "0" && lost === null;
  return {
    kind: twice ? "counted_twice" : "ledger_counts_more",
    tx_hash: twice ? text(first.credit_tx_hash) : null,
    block: null,
    time: null,
    lost,
    credits: rows
      .filter((row) => text(row.credit_id))
      .map((row) => ({
        id: row.credit_id,
        amount: row.credit_amount,
        tx_hash: text(row.credit_tx_hash),
        at: row.credited_at,
        gap_after: row.gap_after,
      })),
  };
}

// The backend takes the person from this audit row, by its id, and credits only what the row records.
export function initDepositGapsApi(app: express.Application, admin: AdminForth) {
  const client = () => admin.resource("deposit_gaps").dataConnector.client;

  route(app, admin, {
    method: "get",
    path: "/deposit-gaps/:id/outflow",
    key: "deposit_gaps:show",
    parse: (req) => (isUuid(req.params?.id) ? { ok: true, value: req.params.id } : refused("Not a gap id")),
    handle: async ({ res, value }) => {
      try {
        const { rows } = await client().query(OUTFLOW_SQL, [value]);
        if (rows.length === 0) {
          res.status(404).json({ error: "No gap where the ledger counts more" });
          return;
        }
        res.json(outflowOf(rows));
      } catch (error: unknown) {
        // DB errors can name columns and roles: log the cause, answer with a state.
        console.error(`gap outflow query failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "The gap's transaction is unavailable" });
      }
    },
  });

  route(app, admin, {
    method: "post",
    path: "/deposit-gaps/:id/credit",
    key: DEPOSIT_GAP_CREDIT_DOOR,
    parse: (req) => parseDepositGapCredit(req.params?.id, req.body),
    audit: (submission) => ({
      action: "deposit_gaps.credit",
      targetType: "deposit_gap_incident",
      targetId: submission.incident_id,
      after: depositGapCreditAttestation(submission),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await creditDepositGap(value.incident_id, toDepositGapCreditRequest(value, auditEventId))),
  });

  route(app, admin, {
    method: "post",
    path: "/deposit-gaps/:id/reverse-credit",
    key: DEPOSIT_GAP_CREDIT_DOOR,
    parse: (req) => parseGapCreditReversal(req.params?.id, req.body),
    audit: ({ incident_id, ...decision }) => ({
      action: "deposit_gaps.reverse_credit",
      targetType: "deposit_gap_incident",
      targetId: incident_id,
      after: decision,
    }),
    handle: async ({ res, value: { incident_id, ...decision }, auditEventId }) =>
      send(res, await reverseGapCredit(incident_id, doorRequest(decision, auditEventId))),
  });
}
