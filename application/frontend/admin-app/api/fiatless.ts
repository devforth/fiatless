import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { sessionCan, type PermissionKey } from "../permissions.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { chainLogoFileName } from "../custom/chainLogo.js";
import { CONSOLE_BASE_URL } from "../custom/consoleUrl.js";
import { resolveDeploymentMode } from "../custom/deploymentMode.js";
import { MAINNET_LISTING } from "../custom/addToken.js";
import { initWithdrawalsApi } from "./withdrawals.js";
import { initAssetsApi } from "./assets.js";
import { initCatalogApi } from "./catalog.js";
import { exactCommand, isFlag, isText, isWhole, orNull } from "./command.js";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || "http://localhost:8080";

// AdminForth's session cookie is Path=<baseUrl>, so a console route outside this prefix gets a silent 401.
export const CONSOLE_API_BASE = `${CONSOLE_BASE_URL}/api`;

const WALLET_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export function isUuid(value: unknown): value is string {
  return typeof value === "string" && WALLET_ID.test(value);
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
  "indexer_profile",
] as const;

const RATE_SOURCE_FIELDS = { coin_code: isText, provider: isText, enabled: orNull(isFlag), reason: isText };
const BLOCKCHAIN_FIELDS = {
  name: isText, symbol: isText, chain_id: isWhole, explorer_url: isText, native_name: isText, native_symbol: isText,
  native_decimals: orNull(isWhole), slip44: orNull(isWhole), signer_profile: isText, node_profile: isText,
  indexer_profile: isText,
};
const CONFIRMATION_POLICY_FIELDS = { required_confirmation_count: isWhole, change_reason: isText };

// The refusal names the missing key, never a role: a role name tells a caller which account to go after.
export function requireAction(
  action: PermissionKey,
  handler: (req: IAdminUserExpressRequest, res: express.Response) => Promise<void>,
) {
  return async (req: IAdminUserExpressRequest, res: express.Response): Promise<void> => {
    if (!sessionCan(req.adminUser, action)) {
      res.status(403).json({ error: `Your role does not hold ${action}` });
      return;
    }
    await handler(req, res);
  };
}

// The console refuses to start unless MODE is exactly testnet or mainnet (runtimeAdmission.ts).
export const onMainnet = () => resolveDeploymentMode({ mode: process.env.MODE }) === "mainnet";

const MAINNET_CONFIRMATIONS =
  "On mainnet, a confirmation policy changes only by a reviewed rotation on the server, as section 3 of the mainnet launch checklist says.";

// Mainnet's backend mounts no operator door (server/router.go): refused before an audit row records a call that cannot run.
export function testnetOnly(
  instead: string,
  handler: (req: IAdminUserExpressRequest, res: express.Response) => Promise<void>,
) {
  return async (req: IAdminUserExpressRequest, res: express.Response): Promise<void> => {
    if (onMainnet()) {
      res.status(403).json({ error: instead });
      return;
    }
    await handler(req, res);
  };
}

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

export function rateSourceAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  body: Record<string, unknown>,
) {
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
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

  app.get(
    `${CONSOLE_API_BASE}/rates`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, "/api/v1/rates", "GET");
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/rates/sources`,
    admin.express.authorize(
      requireAction("custom:rate_sources.configure", async (req, res) => {
        const command = exactCommand((req as unknown as express.Request).body, RATE_SOURCE_FIELDS);
        if (!command.ok) {
          res.status(400).json({ error: command.error });
          return;
        }
        const recorded = await guardWithAudit(auditEvents(), rateSourceAudit(req.adminUser, command.value));
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless({ body: command.value }, res, "/api/v1/rates/sources", "POST");
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/blockchains`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", testnetOnly(MAINNET_LISTING, async (req, res) => {
        const command = exactCommand((req as unknown as express.Request).body, BLOCKCHAIN_FIELDS);
        if (!command.ok) {
          res.status(400).json({ error: command.error });
          return;
        }
        const recorded = await guardWithAudit(
          auditEvents(),
          blockchainConfigurationAudit(req.adminUser, command.value),
        );
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless({ body: command.value }, res, "/api/v1/blockchains", "POST");
      })),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/confirmation-policy`,
    admin.express.authorize(
      requireAction("custom:confirmation_policy.configure", testnetOnly(MAINNET_CONFIRMATIONS, async (req, res) => {
        const blockchainId = String(
          (req as unknown as express.Request).params?.blockchainId ?? "",
        );
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Blockchain id must be a uuid" });
          return;
        }
        const command = exactCommand((req as unknown as express.Request).body, CONFIRMATION_POLICY_FIELDS);
        if (!command.ok) {
          res.status(400).json({ error: command.error });
          return;
        }
        const recorded = await guardWithAudit(
          auditEvents(),
          confirmationPolicyAudit(req.adminUser, blockchainId, command.value),
        );
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless(
          { body: command.value },
          res,
          `/api/v1/blockchains/${encodeURIComponent(blockchainId)}/confirmation-policy`,
          "POST",
        );
      })),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/blockchains`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (req, res) => {
        await proxyToFiatless(req, res, "/api/v1/blockchains", "GET");
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/blockchains/evm/available`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", testnetOnly(MAINNET_LISTING, async (req, res) => {
        await proxyToFiatless(req, res, "/api/v1/blockchains/evm/available", "GET");
      })),
    ),
  );

  // Authorized even for logos: the handler carries the service key. <img> sends the cookie (same origin, under its path).
  app.get(
    `${CONSOLE_API_BASE}/chain-logo/:file`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (req, res) => {
        const file = chainLogoFileName((req as unknown as express.Request).params.file);
        if (!file) {
          res.status(400).json({ error: "Not a logo file name" });
          return;
        }
        res.setHeader("Cache-Control", "public, max-age=3600");
        await proxyToFiatless(req, res, `/static/${file}`, "GET");
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/wallets/:walletId/balances`,
    admin.express.authorize(
      requireAction("wallets:show", async (req, res) => {
        const walletId = (req as unknown as express.Request).params.walletId;
        if (!isWalletId(walletId)) {
          res.status(400).json({ error: "Not a wallet id" });
          return;
        }
        await readWalletBalances(admin, walletId, res);
      }),
    ),
  );

  initWithdrawalsApi(app, admin);
  initAssetsApi(app, admin);
  initCatalogApi(app, admin);
}

// Sums come from the wallet_asset_balances view, the only money object the console's role may read.
// Amounts are cast to text: the postgres connector mutates global type parsers, so only the cast guarantees no float.
async function readWalletBalances(
  admin: AdminForth,
  walletId: string,
  res: express.Response,
): Promise<void> {
  try {
    const result = await admin.resource("wallets").dataConnector.client.query(
      `SELECT chain_asset_id,
              asset_key,
              standard,
              decimals,
              coin_code,
              symbol,
              asset_name,
              logo_url,
              confirmed_amount::text AS confirmed_amount,
              pending_amount::text AS pending_amount,
              transaction_count::text AS transaction_count,
              last_activity_at,
              history_sync_status,
              history_complete
         FROM public.wallet_asset_balances
        WHERE wallet_id = $1
        ORDER BY (standard <> 'native'), confirmed_amount DESC, symbol`,
      [walletId],
    );
    res.json({ balances: result.rows });
  } catch (error: unknown) {
    // DB errors can name columns and roles: log the cause, show the operator a state.
    console.error(`wallet balances query failed: ${error instanceof Error ? error.message : String(error)}`);
    res.status(503).json({ error: "Balances are unavailable" });
  }
}

export type FiatlessCall =
  | { ok: true; response: Response }
  | { ok: false; error: string; status: 502 | 503 };

// Authorization and Content-Type are spread last so no caller header can replace them.
export async function callFiatless(
  path: string,
  method: "GET" | "POST",
  body?: unknown,
  headers: Record<string, string> = {},
): Promise<FiatlessCall> {
  const apiKey = process.env.FIATLESS_API_KEY;
  if (!apiKey) {
    return { ok: false, error: "Backend API credential is not configured", status: 503 };
  }
  try {
    const response = await fetch(`${FIATLESS_BASE_URL}${path}`, {
      method,
      headers: {
        ...headers,
        Authorization: `Bearer ${apiKey}`,
        "Content-Type": "application/json",
      },
      body: method === "POST" ? JSON.stringify(body) : undefined,
    });
    return { ok: true, response };
  } catch {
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

  const contentType = response.headers.get("content-type");
  if (contentType) res.setHeader("Content-Type", contentType);
  res.status(response.status);
  // Buffer, not text: binary bodies (logos) are corrupted by a string round-trip.
  const body = Buffer.from(await response.arrayBuffer());
  if (body.length) {
    res.send(body);
  } else {
    res.end();
  }
}
