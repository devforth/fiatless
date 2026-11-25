import express from "express";
import AdminForth from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { exactCommand, isText, isWhole } from "./command.js";
import { CONSOLE_API_BASE, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";

export const FEE_POLICY_DOOR = "custom:fee_policy.configure";

// The newest revision is what the api prices with from its next start; wei as text, never a lossy Number.
export const FEE_POLICY_SQL = `
  SELECT revision::text AS revision, maximum_gas_limit::text AS maximum_gas_limit,
         maximum_fee_per_gas_atomic::text AS maximum_fee_per_gas_atomic,
         maximum_total_fee_atomic::text AS maximum_total_fee_atomic, created_at
    FROM public.evm_fee_policies
   WHERE blockchain_id = $1
   ORDER BY revision DESC
   LIMIT 1
`;

// The console sends the ceilings alone: the backend keeps the newest revision's estimation.
const FEE_POLICY_FIELDS = {
  maximum_gas_limit: isWhole, maximum_fee_per_gas_atomic: isText, maximum_total_fee_atomic: isText, change_reason: isText,
};

export function initEvmFeesApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const networkOf = (req: unknown) => String((req as express.Request).params?.networkId ?? "");

  app.get(`${CONSOLE_API_BASE}/networks/:networkId/fee-policy`, admin.express.authorize(requireAction("blockchains:show", async (req, res) => {
    const networkId = networkOf(req);
    if (!isUuid(networkId)) {
      res.status(400).json({ error: "Network id must be a uuid" });
      return;
    }
    res.setHeader("Cache-Control", "no-store");
    try {
      const { rows } = await admin.resource("blockchains").dataConnector.client.query(FEE_POLICY_SQL, [networkId]);
      res.json({ policy: rows[0] ?? null });
    } catch (error: unknown) {
      // DB errors can name columns and roles: log the cause, answer with a state.
      console.error(`fee policy query failed: ${error instanceof Error ? error.message : String(error)}`);
      res.status(503).json({ error: "Fee limits are unavailable" });
    }
  })));

  app.post(`${CONSOLE_API_BASE}/networks/:networkId/fee-policy`, admin.express.authorize(requireAction("custom:fee_policy.configure", async (req, res) => {
    const networkId = networkOf(req);
    if (!isUuid(networkId)) {
      res.status(400).json({ error: "Network id must be a uuid" });
      return;
    }
    const command = exactCommand((req as unknown as express.Request).body, FEE_POLICY_FIELDS);
    if (!command.ok) {
      res.status(400).json({ error: command.error });
      return;
    }
    const recorded = await guardWithAudit(auditEvents(), {
      adminUser: req.adminUser as never,
      action: "fee_policy.configure",
      targetType: "blockchain",
      targetId: networkId,
      after: command.value,
    });
    if (!recorded.ok) {
      res.status(503).json({ error: recorded.error });
      return;
    }
    await proxyToFiatless({ body: command.value }, res, `/api/v1/blockchains/${encodeURIComponent(networkId)}/fee-policy`, "POST");
  })));
}
