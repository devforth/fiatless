import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || "http://localhost:8080";

// initInternalApi exposes the small AdminForth-to-Go proxy. The browser
// authenticates to AdminForth; only this server-side proxy knows the Go API key.
export function initInternalApi(app: express.Application, admin: AdminForth) {
  app.post(
    "/api/blockchains",
    admin.express.authorize(async (req: IAdminUserExpressRequest, res: express.Response) => {
      if (req.adminUser?.dbUser?.role !== "superadmin") {
        res.status(403).json({ error: "Only superadmins can configure blockchains" });
        return;
      }
      await proxyToFiatless(req, res, "/api/v1/blockchains", "POST");
    }),
  );

  app.get(
    "/api/blockchains",
    admin.express.authorize(async (req: IAdminUserExpressRequest, res: express.Response) => {
      await proxyToFiatless(req, res, "/api/v1/blockchains", "GET");
    }),
  );

  app.get(
    "/api/blockchains/evm/available",
    admin.express.authorize(async (req: IAdminUserExpressRequest, res: express.Response) => {
      await proxyToFiatless(req, res, "/api/v1/blockchains/evm/available", "GET");
    }),
  );
}

async function proxyToFiatless(
  req: Pick<express.Request, "body">,
  res: express.Response,
  path: string,
  method: "GET" | "POST",
) {
  const apiKey = process.env.FIATLESS_API_KEY;
  if (!apiKey) {
    res.status(503).json({ error: "Backend API credential is not configured" });
    return;
  }

  let response: Response;
  try {
    response = await fetch(`${FIATLESS_BASE_URL}${path}`, {
      method,
      headers: {
        Authorization: `Bearer ${apiKey}`,
        "Content-Type": "application/json",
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
