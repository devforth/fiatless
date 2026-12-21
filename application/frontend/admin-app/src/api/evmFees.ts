import express from "express";
import AdminForth from "adminforth";
import { exactCommand, isText, isWhole } from "./command.js";
import { isUuid, proxyToFiatless } from "./fiatless.js";
import { refused, route, type Parsed } from "./route.js";
import { reasonOf } from "../logSafe.js";

export const FEE_POLICY_DOOR = "custom:fee_policy.configure";

// The newest revision is what the api prices with from its next start; wei as text, never a lossy Number.
export const FEE_POLICY_SQL = `
  SELECT revision::text AS revision, maximum_gas_limit::text AS maximum_gas_limit,
         maximum_fee_per_gas_atomic::text AS maximum_fee_per_gas_atomic,
         maximum_total_fee_atomic::text AS maximum_total_fee_atomic, gas_headroom_bps, base_fee_headroom_bps,
         slow_fee_multiplier_bps, normal_fee_multiplier_bps, fast_fee_multiplier_bps, created_at
    FROM public.evm_fee_policies
   WHERE blockchain_id = $1
   ORDER BY revision DESC
   LIMIT 1
`;

// The ceilings, and any of the estimation's five settings: the backend keeps the newest revision's for one left out. Only
// this door reaches the backend's, which takes no change without the console's row.
const FEE_POLICY_FIELDS = {
  maximum_gas_limit: isWhole,
  maximum_fee_per_gas_atomic: isText,
  maximum_total_fee_atomic: isText,
  gas_headroom_bps: isWhole,
  base_fee_headroom_bps: isWhole,
  slow_fee_multiplier_bps: isWhole,
  normal_fee_multiplier_bps: isWhole,
  fast_fee_multiplier_bps: isWhole,
  change_reason: isText,
};

export function initEvmFeesApi(app: express.Application, admin: AdminForth) {
  const networkOf = (value: unknown): Parsed<string> =>
    isUuid(value) ? { ok: true, value } : refused("Network id must be a uuid");

  route(app, admin, {
    method: "get",
    path: "/networks/:networkId/fee-policy",
    key: "blockchains:show",
    parse: (req) => networkOf(req.params?.networkId),
    handle: async ({ res, value }) => {
      try {
        const { rows } = await admin.resource("blockchains").dataConnector.client.query(FEE_POLICY_SQL, [value]);
        res.json({ policy: rows[0] ?? null });
      } catch (error: unknown) {
        // DB errors can name columns and roles: log the cause, answer with a state.
        console.error(`fee policy query failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "Fee limits are unavailable" });
      }
    },
  });

  route(app, admin, {
    method: "post",
    path: "/networks/:networkId/fee-policy",
    key: FEE_POLICY_DOOR,
    parse: (req) => {
      const network = networkOf(req.params?.networkId);
      if (!network.ok) return network;
      const command = exactCommand(req.body, FEE_POLICY_FIELDS);
      return command.ok ? { ok: true, value: { networkId: network.value, body: command.value } } : command;
    },
    stepUp: true,
    audit: ({ networkId, body }) => ({
      action: "fee_policy.configure",
      targetType: "blockchain",
      targetId: networkId,
      after: body,
    }),
    // The backend takes the person from the row and refuses limits the row does not record.
    handle: ({ res, value, auditEventId }) =>
      proxyToFiatless(
        { body: { ...value.body, console_audit_event_id: auditEventId } },
        res,
        `/api/v1/networks/${encodeURIComponent(value.networkId)}/fee-policy`,
        "POST",
      ),
  });
}
