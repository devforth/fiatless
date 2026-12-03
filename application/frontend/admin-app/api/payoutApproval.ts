import express from "express";
import { randomUUID } from "node:crypto";
import AdminForth from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import {
  approvalSettingsDecision, parseApprovalSettings, parsePayoutDecision, payoutDecisionAudit, toApprovalSettingsRequest,
  toPayoutDecisionRequest,
} from "../custom/payoutApproval.js";
import { decidePayout, payoutApproval, send, setPayoutApproval } from "./publicApi.js";
import { CONSOLE_API_BASE, requireAction } from "./fiatless.js";

// The backend takes the person from the audit row each change writes first, and changes nothing the row does not record.
export function initPayoutApprovalApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

  app.get(
    `${CONSOLE_API_BASE}/payout-approval`,
    admin.express.authorize(
      requireAction("custom:payout_limits.configure", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        send(res, await payoutApproval());
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/payout-approval`,
    admin.express.authorize(
      requireAction("custom:payout_limits.configure", async (req, res) => {
        const parsed = parseApprovalSettings((req as unknown as express.Request).body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const auditEventId = randomUUID();
        const recorded = await guardWithAudit(auditEvents(), {
          adminUser: req.adminUser as never,
          action: "payout_approval.configure",
          targetType: "payout_approval",
          targetId: "install",
          after: approvalSettingsDecision(parsed.value),
        }, auditEventId);
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        send(res, await setPayoutApproval(toApprovalSettingsRequest(parsed.value, auditEventId)));
      }),
    ),
  );

  for (const approve of [true, false]) {
    app.post(
      `${CONSOLE_API_BASE}/withdrawals/:withdrawalId/${approve ? "approve" : "reject"}`,
      admin.express.authorize(
        requireAction("custom:withdrawals.approve", async (req, res) => {
          const request = req as unknown as express.Request;
          const parsed = parsePayoutDecision(request.params?.withdrawalId, approve, request.body);
          if (!parsed.ok) {
            res.status(400).json({ error: parsed.error });
            return;
          }
          const auditEventId = randomUUID();
          const recorded = await guardWithAudit(auditEvents(), {
            adminUser: req.adminUser as never,
            action: approve ? "withdrawals.approve" : "withdrawals.reject",
            targetType: "withdrawal",
            targetId: parsed.value.withdrawal_id,
            after: payoutDecisionAudit(parsed.value),
          }, auditEventId);
          if (!recorded.ok) {
            res.status(503).json({ error: recorded.error });
            return;
          }
          res.setHeader("Cache-Control", "no-store");
          send(res, await decidePayout(parsed.value.withdrawal_id, approve, toPayoutDecisionRequest(parsed.value, auditEventId)));
        }),
      ),
    );
  }
}
