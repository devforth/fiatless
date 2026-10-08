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
import { CONSOLE_API_BASE, proxyToFiatless, requireAction } from "./fiatless.js";

// The backend takes the person from this audit row, by its id, and credits only what the row records.
export function initDepositGapsApi(app: express.Application, admin: AdminForth, mode: DeploymentMode) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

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
