import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { exactCommand, isFlag, isText, isWhole, orNull, type Field } from "./command.js";
import { CATALOG_ASSETS_SQL } from "./catalog.js";
import { isUuid, proxyToFiatless } from "./fiatless.js";
import { coins, createCoin, send } from "./publicApi.js";
import { refused, route, type Parsed } from "./route.js";
import { reasonOf } from "../logSafe.js";

// Describing a contract changes nothing, so it writes no audit row.

type Body = Record<string, unknown>;
type Fields = Readonly<Record<string, Field>>;

// The backend's request types (routes/coins, routes/assets); rate_sources maps a provider to its instrument.
const isTextMap = (value: unknown) =>
  value !== null && typeof value === "object" && !Array.isArray(value) && Object.values(value).every(isText);
const COIN_FIELDS = { code: isText, name: isText, symbol: isText, logo_url: isText, rate_sources: isTextMap };
// An empty instrument removes its provider, so a blank field is sent, not dropped.
const isInstrumentMap = (value: unknown) =>
  value !== null &&
  typeof value === "object" &&
  !Array.isArray(value) &&
  Object.values(value).every((instrument) => typeof instrument === "string");
const PRICE_SOURCE_FIELDS = { rate_sources: isInstrumentMap, reason: isText };
const ADMIT_FIELDS = { contract: isText, coin: isText, decimals: orNull(isWhole), reason: isText };
const ENABLE_FIELDS = { deposit: isFlag, withdraw: isFlag, verification_source: isText, reason: isText };

// What the trail keeps of a body: these names, each of its type, and nothing else it carries.
const projected = (body: Body, fields: Fields): Body =>
  Object.fromEntries(
    Object.entries(fields)
      .filter(([name, field]) => Object.hasOwn(body, name) && field(body[name]))
      .map(([name]) => [name, body[name]]),
  );

function assetAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  action: string,
  targetType: string,
  targetId: string,
  body: Body,
  fields: Fields,
) {
  const after = projected(body, fields);
  return {
    adminUser: adminUser as never,
    action,
    targetType,
    targetId,
    after,
    metadata: { submitted_fields: Object.keys(after) },
  };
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

export function initAssetsApi(app: express.Application, admin: AdminForth, mode: AdminRuntimeMode) {
  const uuidOf = (value: unknown, error: string): Parsed<string> =>
    isUuid(value) ? { ok: true, value } : refused(error);
  /** Exactly the backend's request, or a 400 before anything is recorded. */
  const commandFor = (id: Parsed<string>, body: unknown, fields: Fields): Parsed<Body> => {
    if (!id.ok) return id;
    return exactCommand(body, fields);
  };

  route(app, admin, {
    method: "get",
    path: "/networks/:networkId/assets/describe",
    key: "custom:blockchains.configure",
    parse: (req) => {
      const network = uuidOf(req.params.networkId, "Not a network id");
      if (!network.ok) return network;
      const contract = req.query.contract;
      return typeof contract === "string" && contract.trim() !== ""
        ? { ok: true, value: { network: network.value, contract: contract.trim() } }
        : refused("A contract address is required");
    },
    handle: ({ req, res, value }) =>
      proxyToFiatless(
        req,
        res,
        `/api/v1/networks/${value.network}/assets/describe?contract=${encodeURIComponent(value.contract)}`,
        "GET",
      ),
  });

  route(app, admin, {
    method: "get",
    path: "/networks/:networkId/assets",
    key: "blockchains:show",
    parse: (req) => uuidOf(req.params.networkId, "Not a network id"),
    handle: async ({ res, value }) => {
      try {
        const { rows } = await admin
          .resource("blockchains")
          .dataConnector.client.query(CATALOG_ASSETS_SQL, [mode === "mainnet", value]);
        res.json({ data: rows });
      } catch (error: unknown) {
        // DB errors can name columns and roles: log the cause, answer with a state.
        console.error(`network assets query failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "The network's assets are unavailable" });
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/coins",
    key: "custom:reference.read",
    handle: async ({ res }) => send(res, await coins()),
  });

  route(app, admin, {
    method: "post",
    path: "/coins",
    key: "coins:create",
    parse: (req) => exactCommand(req.body, COIN_FIELDS),
    audit: (body, req) => coinCreateAudit(req.adminUser, body),
    handle: async ({ res, value }) => send(res, await createCoin(value)),
  });

  route(app, admin, {
    method: "post",
    path: "/coins/:coinId/rate-sources",
    key: "custom:coins.price_sources",
    parse: (req) => commandFor(uuidOf(req.params.coinId, "Not a coin id"), req.body, PRICE_SOURCE_FIELDS),
    audit: (body, req) => coinPriceSourcesAudit(req.adminUser, String(req.params.coinId), body),
    handle: ({ req, res, value }) =>
      proxyToFiatless({ body: value }, res, `/api/v1/coins/${req.params.coinId}/rate-sources`, "POST"),
  });

  route(app, admin, {
    method: "post",
    path: "/networks/:networkId/assets",
    key: "custom:blockchains.configure",
    parse: (req) => commandFor(uuidOf(req.params.networkId, "Not a network id"), req.body, ADMIT_FIELDS),
    audit: (body, req) => assetAdmitAudit(req.adminUser, String(req.params.networkId), body),
    handle: ({ req, res, value }) =>
      proxyToFiatless({ body: value }, res, `/api/v1/networks/${req.params.networkId}/assets`, "POST"),
  });

  route(app, admin, {
    method: "post",
    path: "/networks/:networkId/assets/:assetId/enable",
    key: "custom:blockchains.configure",
    parse: (req) => {
      const network = uuidOf(req.params.networkId, "Not a network id");
      return commandFor(network.ok ? uuidOf(req.params.assetId, "Not an asset id") : network, req.body, ENABLE_FIELDS);
    },
    audit: (body, req) => assetEnableAudit(req.adminUser, String(req.params.assetId), body),
    handle: ({ req, res, value }) =>
      proxyToFiatless(
        { body: value },
        res,
        `/api/v1/networks/${req.params.networkId}/assets/${req.params.assetId}/enable`,
        "POST",
      ),
  });
}
