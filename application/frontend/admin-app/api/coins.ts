import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { CONSOLE_API_BASE, proxyToFiatless, requireAction } from "./fiatless.js";

/**
 * Fields of a coin request that are safe to keep forever: every one is public
 * registry data, nothing in a coin is a credential.
 */
export const AUDITED_COIN_FIELDS = [
  "code",
  "name",
  "symbol",
  "logo_url",
  "is_active",
  "rate_sources",
] as const;

/** The audited half: what creating a coin records before it is attempted. */
export function coinCreationAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  body: Record<string, unknown>,
) {
  const requested: Record<string, unknown> = {};
  for (const field of AUDITED_COIN_FIELDS) {
    if (body[field] !== undefined) requested[field] = body[field];
  }
  // The backend trims and lowercases the code before it becomes the identity,
  // so the row names the coin the way the registry will.
  const code = typeof body.code === "string" ? body.code.trim().toLowerCase() : "";
  return {
    adminUser: adminUser as never,
    action: "coins.create",
    targetType: "coin",
    targetId: code === "" ? "unspecified" : code,
    after: requested,
    metadata: { submitted_fields: Object.keys(body) },
  };
}

/**
 * The console's database role holds SELECT only on `coins`, so the AdminForth
 * form stays disabled and this proxy asks the backend to write the row. The
 * role check reuses `blockchains.configure`: permissions are deferred, and
 * creating a coin is the same kind of configuration duty.
 */
export function initCoinsApi(app: express.Application, admin: AdminForth) {
  app.post(
    `${CONSOLE_API_BASE}/coins`,
    admin.express.authorize(
      requireAction("blockchains.configure", async (req, res) => {
        const body = ((req as unknown as express.Request).body ?? {}) as Record<string, unknown>;
        const recorded = await guardWithAudit(
          admin.resource("audit_events") as unknown as ConsoleAuditSink,
          coinCreationAudit(req.adminUser, body),
        );
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        await proxyToFiatless(req, res, "/api/v1/coins", "POST");
      }),
    ),
  );
}
