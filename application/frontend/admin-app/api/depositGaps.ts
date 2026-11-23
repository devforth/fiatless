import express from "express";
import { randomUUID } from "node:crypto";
import AdminForth from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import type { DeploymentMode } from "../custom/deploymentMode.js";
import {
  depositGapCreditAttestation,
  parseDepositGapCredit,
  toDepositGapCreditRequest,
} from "../custom/depositGapCredit.js";
import { CONSOLE_API_BASE, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";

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
    return { ...none, kind: "spent_outside", tx_hash: text(row.tx_hash), block: text(row.block), time: row.block_time ?? null };
  }
  return { ...none, kind: "ledger_counts_more" };
}

// The backend takes the person from this audit row, by its id, and credits only what the row records.
export function initDepositGapsApi(app: express.Application, admin: AdminForth, mode: DeploymentMode) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const client = () => admin.resource("deposit_gaps").dataConnector.client;

  app.get(
    `${CONSOLE_API_BASE}/deposit-gaps/:id/outflow`,
    admin.express.authorize(
      requireAction("deposit_gaps:show", async (req, res) => {
        const id = (req as unknown as express.Request).params?.id;
        if (!isUuid(id)) {
          res.status(400).json({ error: "Not a gap id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        try {
          const { rows } = await client().query(OUTFLOW_SQL, [id]);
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
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/deposit-gaps/:id/credit`,
    admin.express.authorize(
      requireAction("custom:deposit_gaps.credit", async (req, res) => {
        const request = req as unknown as express.Request;
        const parsed = parseDepositGapCredit(request.params?.id, request.body, mode);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const submission = parsed.value;
        const auditEventId = randomUUID();
        const recorded = await guardWithAudit(auditEvents(), {
          adminUser: req.adminUser as never,
          action: "deposit_gaps.credit",
          targetType: "deposit_gap_incident",
          targetId: submission.incident_id,
          after: depositGapCreditAttestation(submission),
        }, auditEventId);
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(
          { body: toDepositGapCreditRequest(submission, auditEventId), adminUser: req.adminUser },
          res,
          `/api/v1/admin/deposit-gaps/${submission.incident_id}/credit`,
          "POST",
        );
      }),
    ),
  );
}
