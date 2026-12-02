import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditEntry, type ConsoleAuditSink } from "../consoleAudit.js";
import { exactCommand, isFlag, isText, isWhole, orNull, type Field } from "./command.js";
import { CATALOG_ASSETS_SQL } from "./catalog.js";
import { CONSOLE_API_BASE, isUuid, onMainnet, proxyToFiatless, requireAction } from "./fiatless.js";
import { coins, createCoin, send } from "./publicApi.js";

// Describing a contract changes nothing, so it writes no audit row.

type Body = Record<string, unknown>;
type Fields = Readonly<Record<string, Field>>;

// The backend's request types (routes/coins, routes/assets); rate_sources maps a provider to its instrument.
const isTextMap = (value: unknown) =>
  value !== null && typeof value === "object" && !Array.isArray(value) && Object.values(value).every(isText);
const COIN_FIELDS = { code: isText, name: isText, symbol: isText, logo_url: isText, rate_sources: isTextMap };
// An empty instrument removes its provider, so a blank field is sent, not dropped.
const isInstrumentMap = (value: unknown) =>
  value !== null && typeof value === "object" && !Array.isArray(value) &&
  Object.values(value).every((instrument) => typeof instrument === "string");
const PRICE_SOURCE_FIELDS = { rate_sources: isInstrumentMap, reason: isText };
const ADMIT_FIELDS = { contract: isText, coin: isText, decimals: orNull(isWhole), reason: isText };
const ENABLE_FIELDS = { deposit: isFlag, withdraw: isFlag, verified_by: isText, reason: isText };

// What the trail keeps of a body: these names, each of its type, and nothing else it carries.
const projected = (body: Body, fields: Fields): Body =>
  Object.fromEntries(Object.entries(fields).filter(([name, field]) => Object.hasOwn(body, name) && field(body[name]))
    .map(([name]) => [name, body[name]]));

function assetAudit(
  adminUser: IAdminUserExpressRequest["adminUser"], action: string, targetType: string, targetId: string,
  body: Body, fields: Fields,
) {
  const after = projected(body, fields);
  return { adminUser: adminUser as never, action, targetType, targetId, after, metadata: { submitted_fields: Object.keys(after) } };
}

/** The same action string the native create hook writes (resources/coins.ts). */
export function coinCreateAudit(adminUser: IAdminUserExpressRequest["adminUser"], body: Body) {
  const code = typeof body.code === "string" ? body.code.trim().toLowerCase() : "";
  return assetAudit(adminUser, "coins.create", "coin", code === "" ? "unspecified" : code, body, COIN_FIELDS);
}

/** Admission names the network: the asset does not exist until the backend answers. */
export function assetAdmitAudit(adminUser: IAdminUserExpressRequest["adminUser"], blockchainId: string, body: Body) {
  return assetAudit(adminUser, "assets.admit", "blockchain", blockchainId, body, ADMIT_FIELDS);
}

export function assetEnableAudit(adminUser: IAdminUserExpressRequest["adminUser"], chainAssetId: string, body: Body) {
  return assetAudit(adminUser, "assets.enable", "chain_asset", chainAssetId, body, ENABLE_FIELDS);
}

export function coinPriceSourcesAudit(adminUser: IAdminUserExpressRequest["adminUser"], coinId: string, body: Body) {
  return assetAudit(adminUser, "coins.price_sources", "coin", coinId, body, PRICE_SOURCE_FIELDS);
}

export function initAssetsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const request = (req: IAdminUserExpressRequest) => req as unknown as express.Request;
  /** Exactly the backend's request, or a 400 before anything is recorded. */
  const commandOf = (req: IAdminUserExpressRequest, res: express.Response, fields: Fields): Body | null => {
    const command = exactCommand(request(req).body, fields);
    if (!command.ok) res.status(400).json({ error: command.error });
    return command.ok ? command.value : null;
  };
  /** Evidence first; a row that cannot be written stops the call. */
  const recorded = async (res: express.Response, entry: ConsoleAuditEntry): Promise<boolean> => {
    const outcome = await guardWithAudit(auditEvents(), entry);
    if (!outcome.ok) res.status(503).json({ error: outcome.error });
    return outcome.ok;
  };

  app.get(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/tokens/describe`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", async (req, res) => {
        const blockchainId = request(req).params.blockchainId;
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        const contract = request(req).query.contract;
        if (typeof contract !== "string" || contract.trim() === "") {
          res.status(400).json({ error: "A contract address is required" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(
          req,
          res,
          `/api/v1/blockchains/${blockchainId}/tokens/describe?contract=${encodeURIComponent(contract.trim())}`,
          "GET",
        );
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/assets`,
    admin.express.authorize(
      requireAction("blockchains:show", async (req, res) => {
        const blockchainId = request(req).params.blockchainId;
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        try {
          const { rows } = await admin.resource("blockchains").dataConnector.client.query(CATALOG_ASSETS_SQL, [onMainnet(), blockchainId]);
          res.json({ data: rows });
        } catch (error: unknown) {
          // DB errors can name columns and roles: log the cause, answer with a state.
          console.error(`network assets query failed: ${error instanceof Error ? error.message : String(error)}`);
          res.status(503).json({ error: "The network's assets are unavailable" });
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/coins`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        send(res, await coins());
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/coins`,
    admin.express.authorize(
      requireAction("coins:create", async (req, res) => {
        const body = commandOf(req, res, COIN_FIELDS);
        if (!body || !(await recorded(res, coinCreateAudit(req.adminUser, body)))) return;
        send(res, await createCoin(body));
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/coins/:coinId/rate-sources`,
    admin.express.authorize(
      requireAction("custom:coins.price_sources", async (req, res) => {
        const coinId = request(req).params.coinId;
        if (!isUuid(coinId)) {
          res.status(400).json({ error: "Not a coin id" });
          return;
        }
        const body = commandOf(req, res, PRICE_SOURCE_FIELDS);
        if (!body || !(await recorded(res, coinPriceSourcesAudit(req.adminUser, coinId, body)))) return;
        await proxyToFiatless({ body }, res, `/api/v1/coins/${coinId}/rate-sources`, "POST");
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/assets`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", async (req, res) => {
        const blockchainId = request(req).params.blockchainId;
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        const body = commandOf(req, res, ADMIT_FIELDS);
        if (!body || !(await recorded(res, assetAdmitAudit(req.adminUser, blockchainId, body)))) return;
        await proxyToFiatless({ body }, res, `/api/v1/blockchains/${blockchainId}/assets`, "POST");
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/assets/:chainAssetId/enable`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", async (req, res) => {
        const { blockchainId, chainAssetId } = request(req).params;
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        if (!isUuid(chainAssetId)) {
          res.status(400).json({ error: "Not a chain asset id" });
          return;
        }
        const body = commandOf(req, res, ENABLE_FIELDS);
        if (!body || !(await recorded(res, assetEnableAudit(req.adminUser, chainAssetId, body)))) return;
        await proxyToFiatless(
          { body },
          res,
          `/api/v1/blockchains/${blockchainId}/assets/${chainAssetId}/enable`,
          "POST",
        );
      }),
    ),
  );
}
