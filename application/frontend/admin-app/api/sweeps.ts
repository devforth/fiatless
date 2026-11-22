import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { exactCommand, isFlag, isText, orNull } from "./command.js";
import { CONSOLE_API_BASE, callFiatless, isUuid, proxyToFiatless, requireAction, testnetOnly } from "./fiatless.js";
import { acknowledgementReason } from "./treasuryIncidents.js";

// The backend's request types (routes/sweeps): what is audited is what it reads. The reason's own rule follows.
const SESSION_FIELDS = { network_id: isText };
const POLICY_FIELDS = { sweep_enabled: orNull(isFlag), minimum_sweep_amount: isText, retain_amount: isText, reason: () => true };

const MAINNET_SWEEPING = "On mainnet, sweep policies are set on the server with fiatless set-sweep-policy and " +
  "fiatless remove-sweep-policy, and sweeping runs on its own.";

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
      requireAction("blockchains:show", testnetOnly(MAINNET_SWEEPING, async (req, res) => {
        const networkId = request(req).query.network_id;
        if (!isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/sweeps/sessions?network_id=${networkId}`, "GET");
      })),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/sweeps/assets`,
    admin.express.authorize(
      requireAction("blockchains:show", testnetOnly(MAINNET_SWEEPING, async (req, res) => {
        const networkId = request(req).query.network_id;
        if (!isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/sweeps/assets?network_id=${networkId}`, "GET");
      })),
    ),
  );

  // Read-only, for whoever reads payout cases, so no field key covers it: only the listed fields leave.
  app.get(
    `${CONSOLE_API_BASE}/sweeps/cases`,
    admin.express.authorize(
      requireAction("outbound_reconciliation_cases:list", testnetOnly(MAINNET_SWEEPING, async (_req, res) => {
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
      })),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/sweeps/sessions`,
    admin.express.authorize(
      requireAction("custom:sweeps.run", testnetOnly(MAINNET_SWEEPING, async (req, res) => {
        const command = exactCommand(request(req).body, SESSION_FIELDS);
        if (!command.ok) {
          res.status(400).json({ error: command.error });
          return;
        }
        const body = command.value;
        if (!isUuid(body.network_id)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        const recorded = await guardWithAudit(auditEvents(), sweepSessionAudit(req.adminUser, body));
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless({ body }, res, "/api/v1/sweeps/sessions", "POST");
      })),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/sweeps/assets/:chainAssetId`,
    admin.express.authorize(
      requireAction("custom:sweeps.run", testnetOnly(MAINNET_SWEEPING, async (req, res) => {
        const chainAssetId = request(req).params.chainAssetId;
        if (!isUuid(chainAssetId)) {
          res.status(400).json({ error: "Not a chain asset id" });
          return;
        }
        const command = exactCommand(request(req).body, POLICY_FIELDS);
        if (!command.ok) {
          res.status(400).json({ error: command.error });
          return;
        }
        // The backend's own reason rule, first: the audit row and the backend then hold the same reason.
        const reason = acknowledgementReason(command.value.reason);
        if (reason === null) {
          res.status(400).json({ error: "A reason is required: 1 to 200 printable characters" });
          return;
        }
        const body = { ...command.value, reason };
        const recorded = await guardWithAudit(
          auditEvents(),
          sweepPolicyAudit(req.adminUser, chainAssetId, body),
        );
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless({ body, adminUser: req.adminUser }, res, `/api/v1/sweeps/assets/${chainAssetId}`, "POST");
      })),
    ),
  );
}
