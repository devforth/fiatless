import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditEntry, type ConsoleAuditSink } from "../consoleAudit.js";
import { MAINNET_LISTING } from "../custom/addToken.js";
import { CONSOLE_API_BASE, isUuid, proxyToFiatless, requireAction, testnetOnly } from "./fiatless.js";

// Describing a contract changes nothing, so it writes no audit row; mainnet mounts none of these but the asset list.

type Body = Record<string, unknown>;

/** The same action string the native create hook writes (resources/coins.ts). */
export function coinCreateAudit(adminUser: IAdminUserExpressRequest["adminUser"], body: Body) {
  const code = typeof body.code === "string" ? body.code.trim().toLowerCase() : "";
  return {
    adminUser: adminUser as never,
    action: "coins.create",
    targetType: "coin",
    targetId: code === "" ? "unspecified" : code,
    after: body,
    metadata: { submitted_fields: Object.keys(body) },
  };
}

/** Admission names the network: the asset does not exist until the backend answers. */
export function assetAdmitAudit(adminUser: IAdminUserExpressRequest["adminUser"], blockchainId: string, body: Body) {
  return {
    adminUser: adminUser as never,
    action: "assets.admit",
    targetType: "blockchain",
    targetId: blockchainId,
    after: body,
    metadata: { submitted_fields: Object.keys(body) },
  };
}

export function assetEnableAudit(adminUser: IAdminUserExpressRequest["adminUser"], chainAssetId: string, body: Body) {
  return {
    adminUser: adminUser as never,
    action: "assets.enable",
    targetType: "chain_asset",
    targetId: chainAssetId,
    after: body,
    metadata: { submitted_fields: Object.keys(body) },
  };
}

export function initAssetsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const request = (req: IAdminUserExpressRequest) => req as unknown as express.Request;
  const bodyOf = (req: IAdminUserExpressRequest) => (request(req).body ?? {}) as Body;
  /** Evidence first; a row that cannot be written stops the call. */
  const recorded = async (res: express.Response, entry: ConsoleAuditEntry): Promise<boolean> => {
    const outcome = await guardWithAudit(auditEvents(), entry);
    if (!outcome.ok) res.status(503).json({ error: outcome.error });
    return outcome.ok;
  };

  app.get(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/tokens/describe`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", testnetOnly(MAINNET_LISTING, async (req, res) => {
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
      })),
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
        // Only the two paging parameters cross with the network id.
        const query = new URLSearchParams({ network_id: blockchainId });
        for (const name of ["cursor", "limit"]) {
          const value = request(req).query[name];
          if (typeof value === "string" && value !== "") query.set(name, value);
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/assets?${query}`, "GET");
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/coins`,
    admin.express.authorize(
      requireAction("custom:reference.read", testnetOnly(MAINNET_LISTING, async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, "/api/v1/coins", "GET");
      })),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/coins`,
    admin.express.authorize(
      requireAction("coins:create", testnetOnly(MAINNET_LISTING, async (req, res) => {
        if (!(await recorded(res, coinCreateAudit(req.adminUser, bodyOf(req))))) return;
        await proxyToFiatless(req, res, "/api/v1/coins", "POST");
      })),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/assets`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", testnetOnly(MAINNET_LISTING, async (req, res) => {
        const blockchainId = request(req).params.blockchainId;
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        if (!(await recorded(res, assetAdmitAudit(req.adminUser, blockchainId, bodyOf(req))))) return;
        await proxyToFiatless(req, res, `/api/v1/blockchains/${blockchainId}/assets`, "POST");
      })),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/blockchains/:blockchainId/assets/:chainAssetId/enable`,
    admin.express.authorize(
      requireAction("custom:blockchains.configure", testnetOnly(MAINNET_LISTING, async (req, res) => {
        const { blockchainId, chainAssetId } = request(req).params;
        if (!isUuid(blockchainId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        if (!isUuid(chainAssetId)) {
          res.status(400).json({ error: "Not a chain asset id" });
          return;
        }
        if (!(await recorded(res, assetEnableAudit(req.adminUser, chainAssetId, bodyOf(req))))) return;
        await proxyToFiatless(
          req,
          res,
          `/api/v1/blockchains/${blockchainId}/assets/${chainAssetId}/enable`,
          "POST",
        );
      })),
    ),
  );
}
