import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { can, roleOf, type AdminAction } from "../roles.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || "http://localhost:8080";

/**
 * The console-to-backend proxy carries a static service key, so nothing the
 * backend records about a call through it can name a person. Two things change
 * that here, and they are not alternatives:
 *
 *  - the console writes its own append-only `audit_events` row naming the
 *    authenticated human BEFORE the call goes out, so the attempt is attributed
 *    whatever the backend does with it;
 *  - the actor travels on `X-Fiatless-Admin-Actor`, so a backend that starts
 *    recording it needs no console change.
 *
 * Only the first is evidence. The header is a claim by a trusted internal
 * caller, and the backend must treat it as one — never as authentication.
 */
export const ACTOR_HEADER = "X-Fiatless-Admin-Actor";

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
 * Route-level half of the role matrix. The resource half lives in each
 * resource's `allowedActions`; both call the same `can`, so a route and a
 * resource cannot drift into disagreeing about who may do what.
 */
export function requireAction(
  action: AdminAction,
  handler: (req: IAdminUserExpressRequest, res: express.Response) => Promise<void>,
) {
  return async (req: IAdminUserExpressRequest, res: express.Response): Promise<void> => {
    if (!can(roleOf(req.adminUser), action)) {
      // Deliberately not "you need role X": an authorization failure should not
      // teach the caller which role to go and acquire.
      res.status(403).json({ error: `Your role may not perform ${action}` });
      return;
    }
    await handler(req, res);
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

// initInternalApi exposes the small AdminForth-to-Go proxy. The browser
// authenticates to AdminForth; only this server-side proxy knows the Go API key.
export function initInternalApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;

  app.post(
    "/api/blockchains",
    admin.express.authorize(
      requireAction("blockchains.configure", async (req, res) => {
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

  app.get(
    "/api/blockchains",
    admin.express.authorize(
      requireAction("console.read", async (req, res) => {
        await proxyToFiatless(req, res, "/api/v1/blockchains", "GET");
      }),
    ),
  );

  app.get(
    "/api/blockchains/evm/available",
    admin.express.authorize(
      requireAction("console.read", async (req, res) => {
        await proxyToFiatless(req, res, "/api/v1/blockchains/evm/available", "GET");
      }),
    ),
  );
}

async function proxyToFiatless(
  req: Pick<express.Request, "body"> & { adminUser?: IAdminUserExpressRequest["adminUser"] },
  res: express.Response,
  path: string,
  method: "GET" | "POST",
) {
  const apiKey = process.env.FIATLESS_API_KEY;
  if (!apiKey) {
    res.status(503).json({ error: "Backend API credential is not configured" });
    return;
  }

  const actor = req.adminUser?.dbUser?.email ?? req.adminUser?.pk ?? "";

  let response: Response;
  try {
    response = await fetch(`${FIATLESS_BASE_URL}${path}`, {
      method,
      headers: {
        Authorization: `Bearer ${apiKey}`,
        "Content-Type": "application/json",
        ...(actor ? { [ACTOR_HEADER]: String(actor) } : {}),
      },
      body: method === "POST" ? JSON.stringify(req.body) : undefined,
    });
  } catch {
    res.status(502).json({ error: "Could not reach backend" });
    return;
  }

  const contentType = response.headers.get("content-type");
  if (contentType) res.setHeader("Content-Type", contentType);
  res.status(response.status);
  const body = await response.text();
  if (body) {
    res.send(body);
  } else {
    res.end();
  }
}
