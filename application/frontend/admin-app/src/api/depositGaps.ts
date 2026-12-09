import express from "express";
import AdminForth from "adminforth";
import {
  depositGapCreditAttestation,
  parseDepositGapCredit,
  toDepositGapCreditRequest,
} from "../../custom/shared/depositGapCredit.js";
import { isUuid } from "./fiatless.js";
import { creditDepositGap, send } from "./publicApi.js";
import { refused, route } from "./route.js";

// What moved the money where the ledger counts more at a customer address (migration 161's view). No address.
export const OUTFLOW_SQL = `
  SELECT credit_id, credit_tx_hash, tx_hash, block_position::text AS block, block_time
    FROM public.deposit_gap_outflows
   WHERE deposit_gap_id = $1
`;

export type Outflow = {
  kind: "counted_twice" | "spent_outside" | "ledger_counts_more";
  tx_hash: string | null;
  block: string | null;
  // The block's time as the driver reads it (a Date, sent as ISO text).
  time: unknown;
  credit_id: string | null;
};

// The runbook's causes, most likely first: a credit a decoder recorded again, then a spend the ledger never debited.
export function outflowOf(row: Record<string, unknown>): Outflow {
  const text = (value: unknown) => (typeof value === "string" && value !== "" ? value : null);
  const none = { tx_hash: null, block: null, time: null, credit_id: null };
  if (text(row.credit_id)) {
    return { ...none, kind: "counted_twice", tx_hash: text(row.credit_tx_hash), credit_id: text(row.credit_id) };
  }
  if (text(row.tx_hash)) {
    return {
      ...none,
      kind: "spent_outside",
      tx_hash: text(row.tx_hash),
      block: text(row.block),
      time: row.block_time ?? null,
    };
  }
  return { ...none, kind: "ledger_counts_more" };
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
        res.json(outflowOf(rows[0]));
      } catch (error: unknown) {
        // DB errors can name columns and roles: log the cause, answer with a state.
        console.error(`gap outflow query failed: ${error instanceof Error ? error.message : String(error)}`);
        res.status(503).json({ error: "The gap's transaction is unavailable" });
      }
    },
  });

  route(app, admin, {
    method: "post",
    path: "/deposit-gaps/:id/credit",
    key: "custom:deposit_gaps.credit",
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
}
