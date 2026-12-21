import { createHash } from "node:crypto";
import { readFile } from "node:fs/promises";
import path from "node:path";

import express from "express";
import type { Express, NextFunction, Request, Response } from "express";

import { CONSOLE_API_BASE } from "./api/fiatless.js";

export const CSP_REPORT_PATH = `${CONSOLE_API_BASE}/csp-report`;

export const REPORTS_PER_MINUTE = 30;

const PERMISSIONS_POLICY = "camera=(), microphone=(), geolocation=(), payment=(), usb=()";

// Exactly the served index.html's inline scripts: the vendor's zoom reader and theme line, and the assistant's zod switch.
export function inlineScriptHashes(html: string): string[] {
  const live = html.replace(/<!--[\s\S]*?-->/g, "");
  return [...live.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)]
    .filter(([, attributes]) => !/\bsrc\s*=/i.test(attributes))
    .map(([, , body]) => `'sha256-${createHash("sha256").update(body, "utf8").digest("base64")}'`);
}

// Inline <style> stays (index.html's page fill, AdminForth's medium-zoom, chat charts); CSS fetches nothing off-origin.
function contentSecurityPolicy(scriptHashes: readonly string[], websocket: string | null): string {
  return [
    "default-src 'self'",
    ["script-src 'self'", ...scriptHashes].join(" "),
    "style-src 'self' 'unsafe-inline'",
    "img-src 'self' data: blob:",
    // The assistant's chat inlines its font as a data: URL.
    "font-src 'self' data:",
    ["connect-src 'self'", ...(websocket ? [websocket] : [])].join(" "),
    "object-src 'none'",
    "base-uri 'self'",
    "frame-ancestors 'none'",
    "form-action 'self'",
    `report-uri ${CSP_REPORT_PATH}`,
  ].join("; ");
}

// The TLS terminator speaks plain HTTP to us; a forged header only earns an HSTS a plain-HTTP browser ignores.
function overTls(req: Request): boolean {
  const forwarded = String(req.headers["x-forwarded-proto"] ?? "")
    .split(",")[0]
    .trim()
    .toLowerCase();
  return req.secure || forwarded === "https";
}

export function secureCookies<T>(value: T): T {
  const secure = (cookie: unknown) =>
    typeof cookie === "string" && !/;\s*secure\s*(;|$)/i.test(cookie)
      ? `${cookie.replace(/;\s*$/, "")}; Secure`
      : cookie;
  return (Array.isArray(value) ? value.map(secure) : secure(value)) as T;
}

// The SPA opens ws(s)://<location.host>/admin/afws; a Host that is not a plain host[:port] gets no source.
function websocketSource(req: Request, tls: boolean): string | null {
  const host = req.headers.host ?? "";
  return /^([A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])(:\d{1,5})?$/.test(host) ? `${tls ? "wss" : "ws"}://${host}` : null;
}

// A blocked URL's query can carry what an injection tried to send out, so only its origin is kept.
function blockedOrigin(value: unknown): string {
  const text = typeof value === "string" ? value : "";
  if (/^[a-z-]{1,24}$/.test(text)) return text;
  try {
    const url = new URL(text);
    return ["http:", "https:", "ws:", "wss:"].includes(url.protocol) ? url.origin : url.protocol.slice(0, -1);
  } catch {
    return "unknown";
  }
}

function directiveName(value: unknown): string {
  const name = typeof value === "string" ? value.trim().split(/\s+/)[0].toLowerCase() : "";
  return /^[a-z-]{1,40}$/.test(name) ? name : "unknown";
}

export function reportLogger(log: (line: string) => void = console.warn, now: () => number = Date.now) {
  let windowStart = -Infinity;
  let logged = 0;
  return (req: Request, res: Response): void => {
    res.status(204).end();
    const report = (req.body as { "csp-report"?: Record<string, unknown> } | undefined)?.["csp-report"];
    if (!report || typeof report !== "object") return;
    // Chat code blocks stay plain by design; the highlighter's refused wasm must not spend the budget.
    if (report["blocked-uri"] === "wasm-eval") return;
    if (now() - windowStart >= 60_000) {
      windowStart = now();
      logged = 0;
    }
    logged += 1;
    if (logged === REPORTS_PER_MINUTE + 1)
      log(`CSP violation reports: over ${REPORTS_PER_MINUTE} this minute, the rest are not logged`);
    if (logged > REPORTS_PER_MINUTE) return;
    const directive = directiveName(report["effective-directive"] ?? report["violated-directive"]);
    log(`CSP violation: ${directive} blocked ${blockedOrigin(report["blocked-uri"])}`);
  };
}

export interface ServedSpa {
  readonly codeInjector: { getServeDir(): string };
}

export function initSecurityHeaders(
  app: Express,
  spa: ServedSpa,
  environment: { readonly CONSOLE_CSP_REPORT_ONLY?: string; readonly NODE_ENV?: string } = process.env,
  log?: (line: string) => void,
): void {
  // Hot reload serves Vite's own index and client, which no fixed policy fits.
  const reportOnly = environment.CONSOLE_CSP_REPORT_ONLY === "1" || environment.NODE_ENV === "development";
  const policyHeader = reportOnly ? "Content-Security-Policy-Report-Only" : "Content-Security-Policy";
  let scriptHashes: string[] | null = null;

  app.disable("x-powered-by");
  app.use(async (req: Request, res: Response, next: NextFunction) => {
    // Read once the bundle exists; until then no inline script runs.
    scriptHashes ??= await readFile(path.join(spa.codeInjector.getServeDir(), "index.html"), "utf8").then(
      inlineScriptHashes,
      () => null,
    );
    const tls = overTls(req);
    res.setHeader(policyHeader, contentSecurityPolicy(scriptHashes ?? [], websocketSource(req, tls)));
    res.setHeader("X-Content-Type-Options", "nosniff");
    res.setHeader("Referrer-Policy", "same-origin");
    res.setHeader("X-Frame-Options", "DENY");
    res.setHeader("Permissions-Policy", PERMISSIONS_POLICY);
    if (tls) {
      res.setHeader("Strict-Transport-Security", "max-age=31536000");
      // AdminForth sets its cookies without Secure; behind TLS none may travel over plain HTTP.
      const setHeader = res.setHeader.bind(res);
      res.setHeader = (name, value) =>
        setHeader(name, name.toLowerCase() === "set-cookie" ? secureCookies(value) : value);
    }
    next();
  });

  // No session: the login page reports before anyone signs in.
  app.post(
    CSP_REPORT_PATH,
    express.json({ type: "application/csp-report", limit: "16kb" }),
    reportLogger(log),
    // A malformed report gets no detail back: the default error page can quote the body.
    (_error: unknown, _req: Request, res: Response, _next: NextFunction) => {
      res.status(400).end();
    },
  );
}
