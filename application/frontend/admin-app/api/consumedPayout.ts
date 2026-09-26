import express from "express";
import { randomUUID } from "node:crypto";
import AdminForth from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { consumedNonceAttestation, parseConsumedNonceSubmission, toConsumedNonceRequest } from "../custom/consumedNonce.js";
import { CONSOLE_API_BASE, proxyToFiatless, requireAction } from "./fiatless.js";

// The backend takes the person from this audit row, by its id, and fails the payout only if the row records this decision.
export function initConsumedPayoutApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

  app.post(
    `${CONSOLE_API_BASE}/withdrawals/:withdrawalId/fail-consumed-nonce`,
    admin.express.authorize(
      requireAction("custom:withdrawals.fail_consumed_nonce", async (req, res) => {
        const request = req as unknown as express.Request;
        const parsed = parseConsumedNonceSubmission(request.params?.withdrawalId, request.body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const submission = parsed.value;
        const auditEventId = randomUUID();
        const recorded = await guardWithAudit(auditEvents(), {
          adminUser: req.adminUser as never,
          action: "withdrawals.fail_consumed_nonce",
          targetType: "withdrawal",
          targetId: submission.withdrawal_id,
          after: consumedNonceAttestation(submission),
        }, auditEventId);
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(
          { body: toConsumedNonceRequest(submission, auditEventId), adminUser: req.adminUser },
          res,
          `/api/v1/admin/withdrawals/${submission.withdrawal_id}/fail-consumed-nonce`,
          "POST",
        );
      }),
    ),
  );
}
