import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { auditSource } from "../consoleAudit.js";
import { chainLogoFileName } from "../../custom/shared/chainLogo.js";
import type { BackendConfig } from "../runtimeAdmission.js";
import { exactCommand, isFlag, isText, isWhole, orNull } from "./command.js";
import { addEVMNetwork, rates, send, setRateSourceState } from "./publicApi.js";
import { refused, route } from "./route.js";
import { BALANCES_SQL } from "./wallets.js";
import { reasonOf } from "../logSafe.js";

export { CONSOLE_API_BASE } from "./route.js";

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export function isUuid(value: unknown): value is string {
  return typeof value === "string" && UUID.test(value);
}

export function isWalletId(value: unknown): value is string {
  return isUuid(value);
}

// The proxy's service key cannot name a person, so the console audits the human before each call goes out.
// These are the network-configuration fields safe to keep forever in that record.
export const AUDITED_BLOCKCHAIN_FIELDS = [
  "name",
  "symbol",
  "chain_id",
  "native_symbol",
  "native_decimals",
  "slip44",
  "signer_profile",
  "node_profile",
  "maximum_gas_limit",
  "maximum_fee_per_gas_atomic",
  "maximum_total_fee_atomic",
] as const;

const RATE_SOURCE_FIELDS = { coin_code: isText, provider: isText, enabled: orNull(isFlag), reason: isText };
const BLOCKCHAIN_FIELDS = {
  name: isText,
  symbol: isText,
  chain_id: isWhole,
  explorer_url: isText,
  native_name: isText,
  native_symbol: isText,
  native_decimals: orNull(isWhole),
  slip44: orNull(isWhole),
  signer_profile: isText,
  node_profile: isText,
  maximum_gas_limit: isWhole,
  maximum_fee_per_gas_atomic: isText,
  maximum_total_fee_atomic: isText,
};
const CONFIRMATION_POLICY_FIELDS = { required_confirmation_count: isWhole, change_reason: isText };

// Recorded before the call: `after` is what was asked for, so a failed change still leaves a record.
export function confirmationPolicyAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  blockchainId: string,
  body: Record<string, unknown>,
) {
  return {
    adminUser: adminUser as never,
    action: "confirmation_policy.configure",
    targetType: "blockchain",
    targetId: blockchainId,
    after: {
      required_confirmation_count: body.required_confirmation_count,
      change_reason: body.change_reason,
    },
    metadata: { submitted_fields: Object.keys(body) },
  };
}

export function blockchainConfigurationAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  body: Record<string, unknown>,
) {
  const requested: Record<string, unknown> = {};
  for (const field of AUDITED_BLOCKCHAIN_FIELDS) {
    if (body[field] !== undefined) requested[field] = body[field];
  }
  return {
    adminUser: adminUser as never,
    action: "blockchains.configure",
    targetType: "blockchain",
    targetId: String(body.chain_id ?? body.name ?? "unspecified"),
    after: requested,
    metadata: { submitted_fields: Object.keys(body) },
  };
}

export function rateSourceAudit(adminUser: IAdminUserExpressRequest["adminUser"], body: Record<string, unknown>) {
  const pair = (field: string) =>
    typeof body[field] === "string" && body[field] !== "" ? String(body[field]) : "unspecified";
  return {
    adminUser: adminUser as never,
    action: "rate_sources.configure",
    targetType: "rate_source",
    targetId: `${pair("coin_code")}:${pair("provider")}`,
    after: { enabled: body.enabled, reason: body.reason ?? null },
    metadata: { submitted_fields: Object.keys(body) },
  };
}

// The browser authenticates to AdminForth; only this server-side proxy holds the backend API key.
export function initInternalApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "get",
    path: "/rates",
    key: "custom:reference.read",
    handle: async ({ res }) => send(res, await rates()),
  });

  route(app, admin, {
    method: "post",
    path: "/rates/sources",
    key: "custom:rate_sources.configure",
    parse: (req) => exactCommand(req.body, RATE_SOURCE_FIELDS),
    stepUp: true,
    audit: (command, req) => rateSourceAudit(req.adminUser, command),
    handle: async ({ res, value, auditEventId }) => send(res, await setRateSourceState(value, auditEventId)),
  });

  route(app, admin, {
    method: "post",
    path: "/networks",
    key: "custom:blockchains.configure",
    parse: (req) => exactCommand(req.body, BLOCKCHAIN_FIELDS),
    audit: (command, req) => blockchainConfigurationAudit(req.adminUser, command),
    handle: async ({ res, value }) => send(res, await addEVMNetwork(value)),
  });

  route(app, admin, {
    method: "post",
    path: "/networks/:networkId/confirmation-policy",
    key: "custom:confirmation_policy.configure",
    parse: (req) =>
      isUuid(req.params.networkId)
        ? exactCommand(req.body, CONFIRMATION_POLICY_FIELDS)
        : refused("Network id must be a uuid"),
    stepUp: true,
    audit: (command, req) => confirmationPolicyAudit(req.adminUser, String(req.params.networkId), command),
    // The backend takes the person from the row and refuses a count the row does not record.
    handle: async ({ req, res, value, auditEventId }) =>
      proxyToFiatless(
        { body: { ...value, console_audit_event_id: auditEventId } },
        res,
        `/api/v1/networks/${encodeURIComponent(String(req.params.networkId))}/confirmation-policy`,
        "POST",
      ),
  });

  route(app, admin, {
    method: "get",
    path: "/networks/evm/available",
    key: "custom:blockchains.configure",
    handle: ({ req, res }) => proxyToFiatless(req, res, "/api/v1/networks/evm/available", "GET"),
  });

  // Authorized even for logos: the handler carries the service key. <img> sends the cookie (same origin, under its path).
  route(app, admin, {
    method: "get",
    path: "/chain-logo/:file",
    key: "custom:reference.read",
    parse: (req) => {
      const file = chainLogoFileName(req.params.file);
      return file ? { ok: true, value: file } : refused("Not a logo file name");
    },
    handle: async ({ req, res, value }) => {
      res.setHeader("Cache-Control", "public, max-age=3600");
      await proxyToFiatless(req, res, `/static/${value}`, "GET");
    },
  });

  route(app, admin, {
    method: "get",
    path: "/wallets/:walletId/balances",
    key: "wallets:show",
    parse: (req) =>
      isWalletId(req.params.walletId) ? { ok: true, value: req.params.walletId } : refused("Not a wallet id"),
    handle: ({ res, value }) => readWalletBalances(admin, value, res),
  });
}

// Sums come from the wallet_asset_balances view, the only money object the console's role may read.
// Amounts are cast to text: the postgres connector mutates global type parsers, so only the cast guarantees no float.
async function readWalletBalances(admin: AdminForth, walletId: string, res: express.Response): Promise<void> {
  try {
    const result = await admin.resource("wallets").dataConnector.client.query(BALANCES_SQL, [[walletId]]);
    res.json({ balances: result.rows });
  } catch (error: unknown) {
    // DB errors can name columns and roles: log the cause, show the operator a state.
    console.error(`wallet balances query failed: ${reasonOf(error)}`);
    res.status(503).json({ error: "Balances are unavailable" });
  }
}

export type FiatlessCall = { ok: true; response: Response } | { ok: false; error: string; status: 502 | 503 | 504 };

let backend: BackendConfig | null = null;

/** The api every console route calls: set once at start from the runtime config, and by tests. */
export function useBackend(config: BackendConfig | null): void {
  backend = config;
}

// undici's own limits are 300 s each; the browser waits 120 s for the slow doors (custom/shared/api.ts).
export const BACKEND_TIMEOUT_MS = { default: 30_000, slow: 120_000 } as const;

// Authorization and Content-Type are spread last so no caller header can replace them. The request's id goes along,
// so the api's log and audit rows name the console request that caused them.
export async function callFiatless(
  path: string,
  method: "GET" | "POST",
  body?: unknown,
  headers: Record<string, string> = {},
  timeoutMs: number = BACKEND_TIMEOUT_MS.default,
): Promise<FiatlessCall> {
  if (!backend?.key) {
    return { ok: false, error: "Backend API credential is not configured", status: 503 };
  }
  const requestId = auditSource()?.request_id;
  try {
    const response = await fetch(`${backend.url}${path}`, {
      method,
      headers: {
        ...headers,
        ...(requestId ? { "X-Request-ID": requestId } : {}),
        Authorization: `Bearer ${backend.key}`,
        "Content-Type": "application/json",
      },
      body: method === "POST" ? JSON.stringify(body) : undefined,
      signal: AbortSignal.timeout(timeoutMs),
    });
    return { ok: true, response };
  } catch (error: unknown) {
    if ((error as { name?: unknown } | null)?.name === "TimeoutError") {
      return { ok: false, error: "The backend did not answer in time", status: 504 };
    }
    return { ok: false, error: "Could not reach backend", status: 502 };
  }
}

export async function proxyToFiatless(
  req: Pick<express.Request, "body"> & { adminUser?: IAdminUserExpressRequest["adminUser"] },
  res: express.Response,
  path: string,
  method: "GET" | "POST",
  headers: Record<string, string> = {},
) {
  const upstream = await callFiatless(path, method, req.body, headers);
  if (!upstream.ok) {
    res.status(upstream.status).json({ error: upstream.error });
    return;
  }
  const { response } = upstream;
  // Buffer, not text: binary bodies (logos) are corrupted by a string round-trip. A body cut by the timeout is no answer.
  const body = await response.arrayBuffer().then(
    (bytes) => Buffer.from(bytes),
    () => null,
  );
  if (body === null) {
    res.status(504).json({ error: "The backend did not answer in time" });
    return;
  }
  const contentType = response.headers.get("content-type");
  if (contentType) res.setHeader("Content-Type", contentType);
  res.status(response.status);
  if (body.length) {
    res.send(body);
  } else {
    res.end();
  }
}
