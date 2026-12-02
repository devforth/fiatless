import express from "express";
import { randomUUID } from "node:crypto";
import AdminForth from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { sessionCan } from "../permissions.js";
import {
  REBIND_DOOR, bindingsForViewer, parseStartOverSubmission, startOverDecision, toStartOverRequest, type TreasuryBinding,
} from "../custom/treasuryBinding.js";
import { send, startNetworkOver, treasuryBindings } from "./publicApi.js";
import { CONSOLE_API_BASE, requireAction } from "./fiatless.js";

// Every viewer of balances learns a network is halted; only who may start it over reads the addresses.
export function initTreasuryBindingApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

  app.get(
    `${CONSOLE_API_BASE}/treasury-bindings`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        const answer = await treasuryBindings();
        if (answer.status !== 200) {
          send(res, answer);
          return;
        }
        const networks = (answer.body as { networks: TreasuryBinding[] }).networks;
        res.json({ networks: bindingsForViewer(networks, sessionCan(req.adminUser, REBIND_DOOR)) });
      }),
    ),
  );

  // The backend takes the person from this audit row, by its id, and starts over only what the row records.
  app.post(
    `${CONSOLE_API_BASE}/treasury-bindings/:networkId/start-over`,
    admin.express.authorize(
      requireAction("custom:treasury.rebind", async (req, res) => {
        const request = req as unknown as express.Request;
        const parsed = parseStartOverSubmission(request.params?.networkId, request.body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const submission = parsed.value;
        const auditEventId = randomUUID();
        const recorded = await guardWithAudit(auditEvents(), {
          adminUser: req.adminUser as never,
          action: "treasury.start_over",
          targetType: "blockchain",
          targetId: submission.network_id,
          after: startOverDecision(submission),
        }, auditEventId);
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        send(res, await startNetworkOver(submission.network_id, toStartOverRequest(submission, auditEventId)));
      }),
    ),
  );
}
