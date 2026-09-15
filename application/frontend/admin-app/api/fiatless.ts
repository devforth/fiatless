import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { sessionCan, type PermissionKey } from "../permissions.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { chainLogoFileName } from "../custom/chainLogo.js";
import { CONSOLE_BASE_URL } from "../custom/consoleUrl.js";
import { initWithdrawalsApi } from "./withdrawals.js";
import { initAssetsApi } from "./assets.js";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || "http://localhost:8080";

/**
 * Every console route lives under the admin base URL because AdminForth issues
 * its session cookie with `Path=/admin` (adminforth/dist/auth.js pins the path
 * to `config.baseUrl`). A browser therefore never sends that cookie to a route
 * at the app root, so `admin.express.authorize` sees no token and answers 401
 * to every same-origin fetch — silently, since an XHR failure looks like an
 * empty screen. Routes registered under this prefix get the cookie.
 *
 * consoleRoutes.test.ts pins the whole class.
 */
export const CONSOLE_API_BASE = `${CONSOLE_BASE_URL}/api`;

const WALLET_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/**
 * A uuid from the browser — a path segment or a query value — that is about
 * to become a primary-key lookup: anything else is a bad request, not a
 * database error.
 */
export function isUuid(value: unknown): value is string {
  return typeof value === "string" && WALLET_ID.test(value);
}

/** A wallet id is one such uuid. */
export function isWalletId(value: unknown): value is string {
  return isUuid(value);
}

/**
 * The proxy carries a static service key, so the backend cannot name a person;
 * the console writes its own `audit_events` row naming the human BEFORE the
 * call goes out.
 */
/** Fields of a network-configuration request that are safe to keep forever. */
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

/**
 * Route-level half of the permission matrix; the resource half is each
 * resource's `allowedActions`, installed by withPermissionGates, and both
 * resolve the same set -- the one the authorize hook attached to the session.
 *
 * The key is named in the refusal. That is deliberate and is not the same as
 * naming a role: a permission key is a thing an administrator can grant, so
 * saying which one is missing is actionable, while "you need to be a
 * security_admin" would teach a caller which account to go after.
 */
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

/**
 * The audit row a confirmation-policy change writes before it is attempted.
 *
 * The blockchain id is the target because a policy version does not exist yet
 * when this is recorded -- the backend mints it. `after` carries what was asked
 * for rather than what happened, which is the point of writing evidence first:
 * a change that then fails still leaves a record that somebody asked for it.
 */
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

/** The audited half: what a console mutation records before it is attempted. */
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

/**
 * Admitting or excluding one (coin, provider) pair. The whole request is four
 * fields, so there is no allowlist to filter: the pair identifies the target,
 * and the decision plus the human's stated reason are the recorded state. The
 * reason is the operator's own words on a destructive change, which is exactly
 * the thing an incident needs and the only place it is kept.
 */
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

// initInternalApi exposes the small AdminForth-to-Go proxy. The browser
// authenticates to AdminForth; only this server-side proxy knows the Go API key.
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

  // Excluding a source removes evidence from a money-adjacent reference and
  // re-admitting one puts it back, so both directions are audited before the
  // call goes out: the proxy carries a service key and cannot name the human.
  app.post(
    `${CONSOLE_API_BASE}/rates/sources`,
    admin.express.authorize(
      requireAction("custom:rate_sources.configure", async (req, res) => {
        const body = ((req as unknown as express.Request).body ?? {}) as Record<string, unknown>;
        const recorded = await guardWithAudit(auditEvents(), rateSourceAudit(req.adminUser, body));
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless(req, res, "/api/v1/rates/sources", "POST");
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/blockchains`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", async (req, res) => {
        const body = ((req as unknown as express.Request).body ?? {}) as Record<string, unknown>;
        const recorded = await guardWithAudit(
          auditEvents(),
          blockchainConfigurationAudit(req.adminUser, body),
        );
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless(req, res, "/api/v1/blockchains", "POST");
      }),
    ),
  );

  // No seeded role is granted custom:confirmation_policy.configure, so today
  // only a `*` holder passes this gate: it decides when a customer's deposit
  // counts as final, and lowering the bar releases money a reorg can still take
  // back. Granting the key to a narrower role is a console action; nothing here
  // needs to change for that.
  app.post(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/confirmation-policy`,
    admin.express.authorize(
      requireAction("custom:confirmation_policy.configure", async (req, res) => {
        const blockchainId = String(
          (req as unknown as express.Request).params?.blockchainId ?? "",
        );
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Blockchain id must be a uuid" });
          return;
        }
        const body = ((req as unknown as express.Request).body ?? {}) as Record<string, unknown>;
        const recorded = await guardWithAudit(
          auditEvents(),
          confirmationPolicyAudit(req.adminUser, blockchainId, body),
        );
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless(
          req,
          res,
          `/api/v1/blockchains/${encodeURIComponent(blockchainId)}/confirmation-policy`,
          "POST",
        );
      }),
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
      requireAction("custom:blockchains.configure", async (req, res) => {
        await proxyToFiatless(req, res, "/api/v1/blockchains/evm/available", "GET");
      }),
    ),
  );

  // Logos come through the console so the browser only ever fetches from its
  // own origin. Authorized like every other route here: the handler carries
  // the backend service key, and an unauthenticated hole in a proxy is worth
  // more to an attacker than the coin logo it serves. The cookie rides along
  // on an <img> because the route is same-origin and under the cookie's path.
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
}

/**
 * One row per asset the wallet has ever been credited in, straight from the
 * read model. The console does not restate any balance arithmetic and does not
 * read `chain_effects`: `wallet_asset_balances` is the only money object
 * `fiatless_admin` is granted, and the sums in it are the database's.
 *
 * Amounts are cast to text in the query. `pg` already hands back numeric and
 * bigint as strings, but the connector mutates global type parsers
 * (@adminforth/connector-postgres does it for timestamps), so the cast is what
 * actually guarantees no balance is ever a JavaScript float.
 *
 * `coin_code` (migration 15) is the join key to the USD reference rates, which
 * are keyed by coins.code. The display `symbol` is NOT that key -- it carries no
 * uniqueness constraint, so joining on it can value a balance at another
 * asset's price and present the answer as a number.
 *
 * `last_activity_at` is the newest block time of the wallet's transactions in
 * this asset. It replaces `last_confirmed_at`, which was when the confirmation
 * worker stamped the row: on a chain whose history was backfilled the two are
 * months apart, and the screen was reporting the backfill rather than the
 * money. It is NULL for an asset whose rows carry no block time yet.
 *
 * `history_complete` (migration 17) says whether the ledger behind the sums is
 * the address's whole history: a deposit wallet's own history_sync_status, or
 * wallet_meta's for the treasury, which nothing had ever walked and whose
 * partial ledger the console presented as a balance 32,000 TRX above the
 * truth. `history_sync_status` is the state behind the flag ('pending',
 * 'running', 'completed', 'failed') or NULL for a wallet nothing tracks.
 */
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
    // The message can name columns and roles; the operator gets a state, the
    // log gets the cause.
    console.error(`wallet balances query failed: ${error instanceof Error ? error.message : String(error)}`);
    res.status(503).json({ error: "Balances are unavailable" });
  }
}

/** The backend's answer, or why there is none. */
export type FiatlessCall =
  | { ok: true; response: Response }
  | { ok: false; error: string; status: 502 | 503 };

/**
 * One request to the Go backend under the service key, shared by the express
 * proxy and the resource hooks that create through the API. Extra headers
 * ride along for the caller that needs one (Idempotency-Key on a withdrawal);
 * the credential and content type are set last so no caller can replace
 * them. A missing credential is a deployment fault (503) and an unreachable
 * host a network fault (502): the operator's message says which.
 */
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

/** Forwards one browser request to the backend and its answer back, bytes intact. */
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
  // Buffer, not text: a PNG logo round-tripped through a JS string is corrupt
  // on arrival. JSON is bytes too, and the backend's Content-Type is forwarded
  // above, so nothing else changes.
  const body = Buffer.from(await response.arrayBuffer());
  if (body.length) {
    res.send(body);
  } else {
    res.end();
  }
}
