// The one way a console route is registered: the session, its key, the request as the door reads it, the audit row
// before anything acts (503 when it cannot be written), then the door. A route without a key does not compile.
import express from "express";
import { randomUUID } from "node:crypto";
import AdminForth, { type AdminUser } from "adminforth";
import { guardWithAudit, type ConsoleAuditEntry, type ConsoleAuditSink } from "../consoleAudit.js";
import { sessionCan, type PermissionKey } from "../permissions.js";
import { cookiesOf, stepUpRefusal } from "../stepUp.js";
import { CONSOLE_BASE_URL } from "../../custom/shared/consoleUrl.js";
import { STEP_UP_REQUIRED } from "../../custom/shared/stepUp.js";

// AdminForth's session cookie is Path=<baseUrl>, so a console route outside this prefix gets a silent 401.
export const CONSOLE_API_BASE = `${CONSOLE_BASE_URL}/api`;

/** A signed-in request: express's params, query and body, and the session AdminForth resolved. */
export type ConsoleRequest = express.Request & { adminUser: AdminUser };

export type Parsed<T> = { ok: true; value: T } | { ok: false; error: string; status?: number };

/** The audit row a door writes first; the session names who acted. */
export type DoorAudit = Omit<ConsoleAuditEntry, "adminUser">;

export type Door<T> = { req: ConsoleRequest; res: express.Response; value: T; auditEventId: string };

/** What route() hands AdminForth's authorize: the tests call it as express would. */
export type RouteHandler = (req: ConsoleRequest, res: express.Response) => Promise<void>;

export type Route<T> = {
  method: "get" | "post";
  /** Under /admin/api. */
  path: `/${string}`;
  /** The key the session must hold; a list admits any one of its keys. */
  key: PermissionKey | readonly PermissionKey[];
  /** The request as the door reads it; a refusal answers its status, 400 by default, before anything is recorded. */
  parse?: (req: ConsoleRequest) => Parsed<T> | Promise<Parsed<T>>;
  /** Written before the door runs, as auditEventId; null only where this request changes and reveals nothing. A POST's
   *  alone: a GET records nothing. */
  audit?: (value: T, req: ConsoleRequest) => DoorAudit | null;
  /** A change to what holds money back: a fresh second-factor code (src/stepUp.ts), asked once the request reads and
   *  before anything is recorded; 428 without one. */
  stepUp?: boolean | ((value: T) => boolean);
  handle: (door: Door<T>) => Promise<void> | void;
};

export const refused = (error: string, status?: number): Parsed<never> => ({
  ok: false,
  error,
  ...(status ? { status } : {}),
});

// Another site's page can POST a form or plain text with the operator's cookie and no preflight: every console write is
// JSON, which a browser sends cross-origin only after asking, and Sec-Fetch-Site, where a browser sends it, names the page.
export function sameOriginWrites(app: express.Application): void {
  app.use(CONSOLE_API_BASE, (req, res, next) => {
    if (req.method !== "POST") return next();
    const site = req.headers["sec-fetch-site"];
    if (site !== undefined && site !== "same-origin" && site !== "none") {
      res.status(403).json({ error: "The console takes changes from its own pages only." });
      return;
    }
    const type = String(req.headers["content-type"] ?? "").split(";")[0];
    if (type.trim().toLowerCase() !== "application/json") {
      res.status(415).json({ error: "A console request carries a JSON body." });
      return;
    }
    next();
  });
}

/** The keys a route admits; the permission tests read them. */
export const keysOf = (key: Route<unknown>["key"] | undefined): readonly PermissionKey[] =>
  typeof key === "string" ? [key] : Array.isArray(key) ? key : [];

// The refusal names a key, never a role: a role name tells a caller which account to go after.
export function route<T = undefined>(app: express.Application, admin: AdminForth, spec: Route<T>): void {
  const keys = keysOf(spec.key);
  if (keys.length === 0 || keys.some((key) => key.trim() === "")) throw new Error(`${spec.path} names no key`);
  // A link, an image or a chart sends a GET with the viewer's session and no click: a door that records is a POST.
  if (spec.method === "get" && spec.audit) throw new Error(`${spec.path} records an audit row on a GET`);
  const handler: RouteHandler = async (req, res) => {
    if (!keys.some((key) => sessionCan(req.adminUser, key))) {
      res
        .status(403)
        .json({ error: `Your role does not hold ${keys.length === 1 ? keys[0] : `any of ${keys.join(", ")}`}` });
      return;
    }
    let value = undefined as T;
    if (spec.parse) {
      const parsed = await spec.parse(req);
      if (!parsed.ok) {
        res.status(parsed.status ?? 400).json({ error: parsed.error });
        return;
      }
      value = parsed.value;
    }
    if (spec.stepUp === true || (typeof spec.stepUp === "function" && spec.stepUp(value))) {
      const refusal = await stepUpRefusal(admin, req.adminUser, {
        headers: req.headers ?? {},
        cookies: cookiesOf(req.headers?.cookie),
        // express's setHeader would drop a cookie another hook set; append keeps both.
        response: { setHeader: (name, value) => void res.append(name, value) },
      });
      if (refusal) {
        res.status(428).json({ error: refusal, code: STEP_UP_REQUIRED });
        return;
      }
    }
    const auditEventId = randomUUID();
    const entry = spec.audit ? spec.audit(value, req) : null;
    if (entry) {
      const audits = admin.resource("audit_events") as unknown as ConsoleAuditSink;
      const recorded = await guardWithAudit(audits, { ...entry, adminUser: req.adminUser }, auditEventId);
      if (!recorded.ok) {
        res.status(503).json({ error: recorded.error });
        return;
      }
    }
    // Live data and secrets ride on a door's answers; a door whose answer may be kept (a logo) says so itself.
    res.setHeader("Cache-Control", "no-store");
    await spec.handle({ req, res, value, auditEventId });
  };
  app[spec.method](`${CONSOLE_API_BASE}${spec.path}`, admin.express.authorize(handler));
}
