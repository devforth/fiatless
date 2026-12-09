import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { exactCommand, isFlag, isText, orNull } from "./command.js";
import { callFiatless, isUuid, proxyToFiatless } from "./fiatless.js";
import { refused, route, type Parsed } from "./route.js";
import { acknowledgementReason } from "./treasuryIncidents.js";

// The backend's request types (routes/sweeps): what is audited is what it reads. The reason's own rule follows.
const SESSION_FIELDS = { network_id: isText };
const POLICY_FIELDS = {
  sweep_enabled: orNull(isFlag),
  minimum_sweep_amount: isText,
  retain_amount: isText,
  reason: () => true,
};
const SWITCH_FIELDS = { enabled: isFlag, reason: () => true };
const INTERVAL_FIELDS = { interval_minutes: (value: unknown) => typeof value === "number", reason: () => true };
// Mirrors ops.MaximumSweepIntervalMinutes: a week.
export const MAXIMUM_SWEEP_INTERVAL_MINUTES = 10080;

// What the console passes on of GET /api/v1/sweeps (routes/sweeps Sweep), with `sent` for its hash.
export const SWEEP_FIELDS = [
  "id",
  "network_id",
  "kind",
  "asset_id",
  "asset_key",
  "symbol",
  "amount",
  "fee",
  "status",
  "failure_code",
  "waiting_code",
  "after_withdrawal_id",
  "created_at",
  "completed_at",
] as const;

// No reason field: Sweep now only runs a planning pass sooner, under every gate the pass keeps.
export function sweepSessionAudit(adminUser: IAdminUserExpressRequest["adminUser"], body: Record<string, unknown>) {
  return {
    adminUser: adminUser as never,
    action: "sweeps.run",
    targetType: "blockchain",
    targetId: typeof body.network_id === "string" && body.network_id !== "" ? body.network_id : "unspecified",
    after: { requested: "sweep_now" },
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

export function sweepSwitchAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  networkId: string,
  body: { enabled: boolean; reason: string },
) {
  return {
    adminUser: adminUser as never,
    action: "sweeps.switch",
    targetType: "blockchain",
    targetId: networkId,
    after: { auto_sweep: body.enabled, reason: body.reason },
    metadata: { submitted_fields: Object.keys(body) },
  };
}

export function sweepIntervalAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  networkId: string,
  body: { interval_minutes: number; reason: string },
) {
  return {
    adminUser: adminUser as never,
    action: "sweeps.interval",
    targetType: "blockchain",
    targetId: networkId,
    after: { interval_minutes: body.interval_minutes || null, reason: body.reason },
    metadata: { submitted_fields: Object.keys(body) },
  };
}

// Both modes mount these: a person controls sweeping on mainnet too.
export function initSweepsApi(app: express.Application, admin: AdminForth) {
  const networkOf = (value: unknown): Parsed<string> =>
    isUuid(value) ? { ok: true, value } : refused("Not a network id");
  // The backend's own reason rule, first: the audit row and the backend then hold the same reason.
  const withReason = <T extends Record<string, unknown>>(body: T, value: unknown): Parsed<T & { reason: string }> => {
    const reason = acknowledgementReason(value);
    return reason === null
      ? refused("A reason is required: 1 to 200 printable characters")
      : { ok: true, value: { ...body, reason } };
  };

  // Whoever may open a network reads its sweeps, so no field key covers them: only the listed fields leave, never a
  // customer address or a transaction hash (which names one), and a hash only as whether anything was sent.
  route(app, admin, {
    method: "get",
    path: "/sweeps",
    key: "blockchains:show",
    parse: (req) => networkOf(req.query.network_id),
    handle: async ({ res, value: networkId }) => {
      const upstream = await callFiatless(`/api/v1/sweeps?network_id=${networkId}`, "GET");
      if (!upstream.ok) {
        res.status(upstream.status).json({ error: upstream.error });
        return;
      }
      const body = (await upstream.response.json().catch(() => null)) as { sweeps?: unknown } | null;
      if (!upstream.response.ok || !Array.isArray(body?.sweeps)) {
        res.status(upstream.response.ok ? 502 : upstream.response.status).json({ error: "Sweeps are unavailable" });
        return;
      }
      const sweeps = body.sweeps.map((item: Record<string, unknown>) => ({
        ...Object.fromEntries(SWEEP_FIELDS.map((field) => [field, item?.[field] ?? null])),
        sent: typeof item?.tx_hash === "string" && item.tx_hash !== "",
      }));
      res.json({ network_id: networkId, sweeps });
    },
  });

  route(app, admin, {
    method: "get",
    path: "/sweeps/assets",
    key: "blockchains:show",
    parse: (req) => networkOf(req.query.network_id),
    handle: ({ req, res, value }) => proxyToFiatless(req, res, `/api/v1/sweeps/assets?network_id=${value}`, "GET"),
  });

  route(app, admin, {
    method: "post",
    path: "/sweeps/sessions",
    key: "custom:sweeps.run",
    parse: (req) => {
      const command = exactCommand(req.body, SESSION_FIELDS);
      return !command.ok ? command : isUuid(command.value.network_id) ? command : refused("Not a network id");
    },
    audit: (body, req) => sweepSessionAudit(req.adminUser, body),
    handle: ({ res, value }) => proxyToFiatless({ body: value }, res, "/api/v1/sweeps/sessions", "POST"),
  });

  route(app, admin, {
    method: "post",
    path: "/sweeps/assets/:chainAssetId",
    key: "custom:sweeps.run",
    parse: (req) => {
      if (!isUuid(req.params.chainAssetId)) return refused("Not a chain asset id");
      const command = exactCommand(req.body, POLICY_FIELDS);
      return command.ok ? withReason(command.value, command.value.reason) : command;
    },
    audit: (body, req) => sweepPolicyAudit(req.adminUser, String(req.params.chainAssetId), body),
    handle: ({ req, res, value }) =>
      proxyToFiatless(
        { body: value, adminUser: req.adminUser },
        res,
        `/api/v1/sweeps/assets/${req.params.chainAssetId}`,
        "POST",
      ),
  });

  route(app, admin, {
    method: "post",
    path: "/sweeps/networks/:networkId",
    key: "custom:sweeps.run",
    parse: (req) => {
      const network = networkOf(req.params.networkId);
      if (!network.ok) return network;
      const command = exactCommand(req.body, SWITCH_FIELDS);
      if (!command.ok) return command;
      if (typeof command.value.enabled !== "boolean")
        return refused("Say whether auto sweep is on: enabled, true or false");
      return withReason({ enabled: command.value.enabled }, command.value.reason);
    },
    audit: (body, req) => sweepSwitchAudit(req.adminUser, String(req.params.networkId), body),
    handle: ({ req, res, value }) =>
      proxyToFiatless(
        { body: value, adminUser: req.adminUser },
        res,
        `/api/v1/sweeps/networks/${req.params.networkId}`,
        "POST",
      ),
  });

  // Auto sweep's pace: the backend's own switch route, with the interval alone.
  route(app, admin, {
    method: "post",
    path: "/sweeps/networks/:networkId/interval",
    key: "custom:sweeps.interval",
    parse: (req) => {
      const network = networkOf(req.params.networkId);
      if (!network.ok) return network;
      const command = exactCommand(req.body, INTERVAL_FIELDS);
      const minutes =
        command.ok && typeof command.value.interval_minutes === "number" ? command.value.interval_minutes : NaN;
      if (!command.ok || !Number.isInteger(minutes) || minutes < 0 || minutes > MAXIMUM_SWEEP_INTERVAL_MINUTES) {
        return refused(`Give the interval in whole minutes, 0 to ${MAXIMUM_SWEEP_INTERVAL_MINUTES}`);
      }
      return withReason({ interval_minutes: minutes }, command.value.reason);
    },
    audit: (body, req) => sweepIntervalAudit(req.adminUser, String(req.params.networkId), body),
    handle: ({ req, res, value }) =>
      proxyToFiatless(
        { body: value, adminUser: req.adminUser },
        res,
        `/api/v1/sweeps/networks/${req.params.networkId}`,
        "POST",
      ),
  });
}
