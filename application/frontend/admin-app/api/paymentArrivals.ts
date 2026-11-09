import express from "express";
import { randomUUID } from "node:crypto";
import AdminForth from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import {
  parsePaymentArrivalsDecision,
  paymentArrivalsAttestation,
  toPaymentArrivalsRequest,
} from "../custom/paymentArrivals.js";
import { CONSOLE_API_BASE, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";

// The review is the door's own read; the backend takes the person from the audit row and decides only what it records.
export function initPaymentArrivalsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

  app.get(
    `${CONSOLE_API_BASE}/transactions/:transactionId/unrequested-arrivals`,
    admin.express.authorize(
      requireAction("custom:unrequested_arrivals.decide", async (req, res) => {
        const transactionId = (req as unknown as express.Request).params?.transactionId;
        if (!isUuid(transactionId)) {
          res.status(400).json({ error: "A transaction id is required" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(
          { body: undefined, adminUser: req.adminUser },
          res,
          `/api/v1/admin/transactions/${transactionId.toLowerCase()}/unrequested-arrivals`,
          "GET",
        );
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/transactions/:transactionId/unrequested-arrivals`,
    admin.express.authorize(
      requireAction("custom:unrequested_arrivals.decide", async (req, res) => {
        const request = req as unknown as express.Request;
        const parsed = parsePaymentArrivalsDecision(request.params?.transactionId, request.body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const decision = parsed.value;
        const auditEventId = randomUUID();
        const recorded = await guardWithAudit(auditEvents(), {
          adminUser: req.adminUser as never,
          action: "unrequested_arrivals.decide",
          targetType: "chain_transaction",
          targetId: decision.transaction_id,
          after: paymentArrivalsAttestation(decision),
        }, auditEventId);
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(
          { body: toPaymentArrivalsRequest(decision, auditEventId), adminUser: req.adminUser },
          res,
          `/api/v1/admin/transactions/${decision.transaction_id}/unrequested-arrivals`,
          "POST",
        );
      }),
    ),
  );
}
