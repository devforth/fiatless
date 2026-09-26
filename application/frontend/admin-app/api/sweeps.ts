import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { CONSOLE_API_BASE, callFiatless, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";

const SWEEP_CASE_FIELDS = [
  "id", "network_id", "chain_name", "network", "leg_id", "leg_kind", "symbol", "reason", "last_code",
  "attention_requested_at", "age_seconds",
] as const;

// No reason field: opening a session only runs the lane's own tick sooner.
export function sweepSessionAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  body: Record<string, unknown>,
) {
  return {
    adminUser: adminUser as never,
    action: "sweeps.run",
    targetType: "blockchain",
    targetId: typeof body.network_id === "string" && body.network_id !== "" ? body.network_id : "unspecified",
    after: { requested: "open_session" },
    metadata: { submitted_fields: Object.keys(body) },
  };
}

export function sweepPolicyAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  chainAssetId: string,
  body: Record<string, unknown>,
) {
  return {
    adminUser: adminUser as never,
    action: "sweeps.policy",
    targetType: "chain_asset",
    targetId: chainAssetId,
    after: {
      sweep_enabled: body.sweep_enabled,
      minimum_sweep_amount: body.minimum_sweep_amount ?? null,
      retain_amount: body.retain_amount ?? null,
      reason: body.reason ?? null,
    },
    metadata: { submitted_fields: Object.keys(body) },
  };
}

export function initSweepsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const request = (req: IAdminUserExpressRequest) => req as unknown as express.Request;

  app.get(
    `${CONSOLE_API_BASE}/sweeps/sessions`,
    admin.express.authorize(
      requireAction("blockchains:show", async (req, res) => {
        const networkId = request(req).query.network_id;
        if (!isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/sweeps/sessions?network_id=${networkId}`, "GET");
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/sweeps/assets`,
    admin.express.authorize(
      requireAction("blockchains:show", async (req, res) => {
        const networkId = request(req).query.network_id;
        if (!isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/sweeps/assets?network_id=${networkId}`, "GET");
      }),
    ),
  );

  // Read-only, for whoever reads payout cases, so no field key covers it: only the listed fields leave.
  app.get(
    `${CONSOLE_API_BASE}/sweeps/cases`,
    admin.express.authorize(
      requireAction("outbound_reconciliation_cases:list", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        const upstream = await callFiatless("/api/v1/sweeps/cases", "GET");
        if (!upstream.ok) {
          res.status(upstream.status).json({ error: upstream.error });
          return;
        }
        const body = (await upstream.response.json().catch(() => null)) as { cases?: unknown; total?: unknown } | null;
        if (!upstream.response.ok || !Array.isArray(body?.cases)) {
          res.status(upstream.response.ok ? 502 : upstream.response.status).json({ error: "Sweep cases are unavailable" });
          return;
        }
        const cases = body.cases.map((item: Record<string, unknown>) =>
          Object.fromEntries(SWEEP_CASE_FIELDS.map((field) => [field, item?.[field] ?? null])));
        res.json({ cases, total: typeof body.total === "number" ? body.total : cases.length });
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/sweeps/sessions`,
    admin.express.authorize(
      requireAction("custom:sweeps.run", async (req, res) => {
        const body = (request(req).body ?? {}) as Record<string, unknown>;
        if (!isUuid(body.network_id)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        const recorded = await guardWithAudit(auditEvents(), sweepSessionAudit(req.adminUser, body));
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless(req, res, "/api/v1/sweeps/sessions", "POST");
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`,
    admin.express.authorize(
      requireAction("custom:sweeps.run", async (req, res) => {
        const chainAssetId = request(req).params.chainAssetId;
        if (!isUuid(chainAssetId)) {
          res.status(400).json({ error: "Not a chain asset id" });
          return;
        }
        const body = (request(req).body ?? {}) as Record<string, unknown>;
        const recorded = await guardWithAudit(
          auditEvents(),
          sweepPolicyAudit(req.adminUser, chainAssetId, body),
        );
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless(req, res, `/api/v1/sweeps/assets/${chainAssetId}`, "POST");
      }),
    ),
  );
}
