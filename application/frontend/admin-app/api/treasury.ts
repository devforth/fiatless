import express from "express";
import { randomUUID } from "node:crypto";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import type { DeploymentMode } from "../custom/deploymentMode.js";
import { parseCountSubmission, toCountRequest, type CountSubmission } from "../custom/treasuryCount.js";
import { CONSOLE_API_BASE, proxyToFiatless, requireAction } from "./fiatless.js";

function treasuryCountAudit(adminUser: IAdminUserExpressRequest["adminUser"], submission: CountSubmission) {
  return {
    adminUser: adminUser as never,
    action: "treasury.count",
    targetType: "chain_asset",
    targetId: submission.chain_asset_id,
    after: {
      network_id: submission.network_id,
      position: submission.position,
      expected_gap: submission.expected_gap,
      reason: submission.reason,
    },
  };
}

export function initTreasuryApi(app: express.Application, admin: AdminForth, mode: DeploymentMode) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

  app.get(
    `${CONSOLE_API_BASE}/treasury`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, "/api/v1/admin/treasury", "GET");
      }),
    ),
  );

  // The backend reads this audit row by its id and takes the person from it, so the row goes first.
  app.post(
    `${CONSOLE_API_BASE}/treasury/counts`,
    admin.express.authorize(
      requireAction("custom:treasury.count", async (req, res) => {
        const parsed = parseCountSubmission((req as unknown as express.Request).body, mode);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const auditEventId = randomUUID();
        const recorded = await guardWithAudit(auditEvents(), treasuryCountAudit(req.adminUser, parsed.value), auditEventId);
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(
          { body: toCountRequest(parsed.value, auditEventId), adminUser: req.adminUser },
          res,
          "/api/v1/treasury/counts",
          "POST",
        );
      }),
    ),
  );
}
