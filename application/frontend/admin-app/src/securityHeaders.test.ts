import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import net, { type AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import express from "express";

import {
  CSP_REPORT_PATH,
  REPORTS_PER_MINUTE,
  initSecurityHeaders,
  inlineScriptHashes,
  reportLogger,
} from "./securityHeaders.js";

const INDEX = `<!DOCTYPE html>
<html><head>
<!--
    <script>
      document.documentElement.classList.remove('dark')
  </script> -->
<script > document.documentElement.classList.add('dark') </script>
    <style > html,body{background:#0E1318} </style>
    <script type="module" crossorigin src="/admin/assets/index.js"></script>
  </head><body>
    <script>
      const embedZoom = 1;
    </script>
  </body></html>`;

const sha = (text: string) => `'sha256-${createHash("sha256").update(text, "utf8").digest("base64")}'`;

async function withConsole(
  options: { html?: string | null; env?: Record<string, string> } = {},
  run: (base: string, lines: string[]) => Promise<void>,
) {
  const serveDir = mkdtempSync(path.join(tmpdir(), "csp-"));
  const html = options.html === undefined ? INDEX : options.html;
  if (html !== null) writeFileSync(path.join(serveDir, "index.html"), html);
  const app = express();
  const lines: string[] = [];
  initSecurityHeaders(app, { codeInjector: { getServeDir: () => serveDir } }, options.env ?? {}, (line) =>
    lines.push(line),
  );
  app.use((_req, res) => {
    res.status(200).send("served");
  });
  const server = app.listen(0);
  try {
    await new Promise((resolve) => server.once("listening", resolve));
    await run(`http://127.0.0.1:${(server.address() as AddressInfo).port}`, lines);
  } finally {
    server.close();
    rmSync(serveDir, { recursive: true, force: true });
  }
}

function directives(policy: string | null): Map<string, string[]> {
  assert.ok(policy, "no policy header");
  return new Map(
    policy.split(";").map((part) => {
      const [name, ...sources] = part.trim().split(/\s+/);
      return [name, sources];
    }),
  );
}

test("every console response carries the security headers", async () => {
  await withConsole({}, async (base) => {
    for (const url of ["/admin/login", "/admin/assets/index.js", "/admin/adminapi/v1/get_config", "/elsewhere"]) {
      const response = await fetch(base + url);
      assert.equal(await response.text(), "served");
      assert.ok(response.headers.get("content-security-policy"), `${url}: no CSP`);
      assert.equal(response.headers.get("content-security-policy-report-only"), null);
      assert.equal(response.headers.get("x-content-type-options"), "nosniff");
      assert.equal(response.headers.get("referrer-policy"), "same-origin");
      assert.equal(response.headers.get("x-frame-options"), "DENY");
      assert.equal(
        response.headers.get("permissions-policy"),
        "camera=(), microphone=(), geolocation=(), payment=(), usb=()",
      );
      assert.equal(response.headers.get("x-powered-by"), null);
    }
  });
});

test("the policy keeps scripts, images, connections and framing to this origin", async () => {
  await withConsole({}, async (base) => {
    const response = await fetch(`${base}/admin/login`);
    const policy = directives(response.headers.get("content-security-policy"));
    const port = new URL(base).port;
    assert.deepEqual(policy.get("default-src"), ["'self'"]);
    assert.deepEqual(policy.get("img-src"), ["'self'", "data:", "blob:"]);
    assert.deepEqual(policy.get("font-src"), ["'self'", "data:"]);
    assert.deepEqual(policy.get("connect-src"), ["'self'", `ws://127.0.0.1:${port}`]);
    assert.deepEqual(policy.get("object-src"), ["'none'"]);
    assert.deepEqual(policy.get("base-uri"), ["'self'"]);
    assert.deepEqual(policy.get("frame-ancestors"), ["'none'"]);
    assert.deepEqual(policy.get("form-action"), ["'self'"]);
    assert.deepEqual(policy.get("report-uri"), [CSP_REPORT_PATH]);
    const scripts = policy.get("script-src") ?? [];
    assert.equal(scripts[0], "'self'");
    for (const source of scripts.slice(1))
      assert.match(source, /^'sha256-[A-Za-z0-9+/]+=*'$/, `script-src allows ${source}`);
    // The one exception: every page carries inline <style>, the page fill in index.html and AdminForth's medium-zoom.
    assert.deepEqual(policy.get("style-src"), ["'self'", "'unsafe-inline'"]);
    // The design's adversarial check: an injected image or chart URL toward another host has nowhere to go.
    for (const name of ["img-src", "font-src", "connect-src", "script-src", "default-src"]) {
      assert.ok(
        !(policy.get(name) ?? []).some(
          (source) => source.includes("attacker.invalid") || source === "*" || source === "https:",
        ),
      );
    }
  });
});

test("the websocket source follows the request's host and scheme, and a malformed host gets none", async () => {
  await withConsole({}, async (base) => {
    const { port } = new URL(base);
    const connect = async (headers: Record<string, string>) =>
      directives((await fetch(`${base}/admin`, { headers })).headers.get("content-security-policy")).get("connect-src");
    assert.deepEqual(await connect({ "x-forwarded-proto": "https" }), ["'self'", `wss://127.0.0.1:${port}`]);
    const raw = await new Promise<string>((resolve, reject) => {
      const socket = net.connect(Number(port), "127.0.0.1", () => {
        socket.write("GET /admin HTTP/1.1\r\nHost: evil.invalid;script-src *\r\nConnection: close\r\n\r\n");
      });
      let text = "";
      socket.on("data", (chunk: Buffer) => (text += chunk.toString()));
      socket.on("end", () => resolve(text));
      socket.on("error", reject);
    });
    const header = raw.split("\r\n").find((line) => line.toLowerCase().startsWith("content-security-policy:")) ?? "";
    assert.match(header, /connect-src 'self'; /);
    assert.doesNotMatch(header, /evil\.invalid|script-src \*/);
  });
});

test("the served index's inline scripts are allowed by hash; commented-out and external ones are not", () => {
  assert.deepEqual(inlineScriptHashes(INDEX), [
    sha(" document.documentElement.classList.add('dark') "),
    sha("\n      const embedZoom = 1;\n    "),
  ]);
});

test("the policy lists the served index's script hashes, and none before the bundle exists", async () => {
  await withConsole({}, async (base) => {
    const policy = directives((await fetch(`${base}/admin`)).headers.get("content-security-policy"));
    assert.deepEqual(policy.get("script-src"), ["'self'", ...inlineScriptHashes(INDEX)]);
  });
  await withConsole({ html: null }, async (base) => {
    const policy = directives((await fetch(`${base}/admin`)).headers.get("content-security-policy"));
    assert.deepEqual(policy.get("script-src"), ["'self'"]);
  });
});

test("HSTS is sent only when the request came over TLS", async () => {
  await withConsole({}, async (base) => {
    const hsts = async (headers: Record<string, string> = {}) =>
      (await fetch(`${base}/admin`, { headers })).headers.get("strict-transport-security");
    assert.equal(await hsts(), null);
    assert.equal(await hsts({ "x-forwarded-proto": "http" }), null);
    assert.equal(await hsts({ "x-forwarded-proto": "https" }), "max-age=31536000");
    assert.equal(await hsts({ "x-forwarded-proto": "HTTPS, http" }), "max-age=31536000");
  });
});

test("behind TLS every cookie is Secure, as AdminForth sets them, and over plain HTTP none is changed", async () => {
  const serveDir = mkdtempSync(path.join(tmpdir(), "csp-"));
  const app = express();
  initSecurityHeaders(app, { codeInjector: { getServeDir: () => serveDir } }, {}, () => {});
  // AdminForth appends each cookie (servers/express.js); a plugin may set one that is Secure already.
  app.use((_req, res) => {
    res.append(
      "Set-Cookie",
      "adminforth_fiatless_jwt=t; Path=/admin; HttpOnly; SameSite=Strict; Expires=Thu, 01 Jan 2099 00:00:00 GMT",
    );
    res.append("Set-Cookie", "adminforth_fiatless_nonce=n; Path=/admin; HttpOnly; SameSite=Strict; Secure");
    res.setHeader("Set-Cookie", [
      ...(res.getHeader("Set-Cookie") as string[]),
      "adminforth_fiatless_device=d; Path=/admin;SameSite=Strict;",
    ]);
    res.status(200).send("served");
  });
  const server = app.listen(0);
  try {
    await new Promise((resolve) => server.once("listening", resolve));
    const base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
    const cookies = async (headers: Record<string, string> = {}) =>
      (await fetch(`${base}/admin/x`, { headers })).headers.getSetCookie();
    const overTls = await cookies({ "x-forwarded-proto": "https" });
    assert.equal(overTls.length, 3);
    for (const cookie of overTls) assert.equal(cookie.match(/;\s*Secure\s*(;|$)/gi)?.length, 1, cookie);
    assert.equal(overTls[2], "adminforth_fiatless_device=d; Path=/admin;SameSite=Strict; Secure");
    const plain = await cookies();
    assert.deepEqual(
      plain.map((cookie) => /;\s*Secure\s*(;|$)/i.test(cookie)),
      [false, true, false],
    );
  } finally {
    server.close();
    rmSync(serveDir, { recursive: true, force: true });
  }
});

test("CONSOLE_CSP_REPORT_ONLY=1 and hot reload report violations instead of enforcing", async () => {
  for (const env of [{ CONSOLE_CSP_REPORT_ONLY: "1" }, { NODE_ENV: "development" }] as Record<string, string>[]) {
    await withConsole({ env }, async (base) => {
      const response = await fetch(`${base}/admin`);
      assert.equal(response.headers.get("content-security-policy"), null);
      assert.ok(directives(response.headers.get("content-security-policy-report-only")).get("img-src"));
    });
  }
  for (const env of [
    { CONSOLE_CSP_REPORT_ONLY: "0" },
    { CONSOLE_CSP_REPORT_ONLY: "" },
    { NODE_ENV: "production" },
  ] as Record<string, string>[]) {
    await withConsole({ env }, async (base) => {
      const response = await fetch(`${base}/admin`);
      assert.ok(response.headers.get("content-security-policy"), JSON.stringify(env));
      assert.equal(response.headers.get("content-security-policy-report-only"), null);
    });
  }
});

function cspReport(fields: Record<string, unknown>) {
  return {
    method: "POST",
    headers: { "content-type": "application/csp-report" },
    body: JSON.stringify({ "csp-report": fields }),
  };
}

test("a violation report logs only the directive and the blocked origin, and echoes nothing", async () => {
  await withConsole({}, async (base, lines) => {
    const response = await fetch(
      base + CSP_REPORT_PATH,
      cspReport({
        "document-uri": "http://console/admin/resource/payments?secret=doc",
        "effective-directive": "img-src",
        "violated-directive": "img-src 'self' data: blob:",
        "blocked-uri": "https://attacker.invalid/p.png?d=LEAKED-ADDRESS",
        "script-sample": "SAMPLE",
      }),
    );
    assert.equal(response.status, 204);
    assert.equal(await response.text(), "");
    assert.deepEqual(lines, ["CSP violation: img-src blocked https://attacker.invalid"]);

    lines.length = 0;
    await fetch(
      base + CSP_REPORT_PATH,
      cspReport({ "violated-directive": "script-src-elem", "blocked-uri": "inline" }),
    );
    await fetch(
      base + CSP_REPORT_PATH,
      cspReport({ "effective-directive": "img-src\nFAKE LOG LINE", "blocked-uri": "x\ny" }),
    );
    await fetch(
      base + CSP_REPORT_PATH,
      cspReport({ "effective-directive": "<b>img-src</b>", "blocked-uri": "javascript:alert(1)" }),
    );
    await fetch(
      base + CSP_REPORT_PATH,
      cspReport({ "effective-directive": "connect-src", "blocked-uri": "wss://attacker.invalid:444/x?y" }),
    );
    assert.deepEqual(lines, [
      "CSP violation: script-src-elem blocked inline",
      "CSP violation: img-src blocked unknown",
      "CSP violation: unknown blocked javascript",
      "CSP violation: connect-src blocked wss://attacker.invalid:444",
    ]);

    const malformed = await fetch(base + CSP_REPORT_PATH, {
      method: "POST",
      headers: { "content-type": "application/csp-report" },
      body: '{"csp-report": ECHOED-BODY',
    });
    assert.equal(malformed.status, 400);
    assert.equal(await malformed.text(), "");

    lines.length = 0;
    const oversized = await fetch(
      base + CSP_REPORT_PATH,
      cspReport({ "effective-directive": "img-src", "blocked-uri": "data", "script-sample": "x".repeat(32 * 1024) }),
    );
    assert.equal(oversized.status, 400);
    assert.deepEqual(lines, []);
  });
});

const DROPPED = `CSP violation reports: over ${REPORTS_PER_MINUTE} this minute, the rest are not logged`;

test("violation reports are rate-limited, so a flood cannot fill the log, and the cut is logged once", async () => {
  await withConsole({}, async (base, lines) => {
    for (let sent = 0; sent < REPORTS_PER_MINUTE + 10; sent += 1) {
      const response = await fetch(
        base + CSP_REPORT_PATH,
        cspReport({ "effective-directive": "img-src", "blocked-uri": "data" }),
      );
      assert.equal(response.status, 204);
    }
    assert.equal(lines.length, REPORTS_PER_MINUTE + 1);
    assert.equal(lines.filter((line) => line === "CSP violation: img-src blocked data").length, REPORTS_PER_MINUTE);
    assert.equal(lines.at(-1), DROPPED);
  });
});

test("the chat's refused wasm highlighter is neither logged nor counted against the budget", async () => {
  await withConsole({}, async (base, lines) => {
    for (let sent = 0; sent < REPORTS_PER_MINUTE + 10; sent += 1) {
      const response = await fetch(
        base + CSP_REPORT_PATH,
        cspReport({ "effective-directive": "script-src", "blocked-uri": "wasm-eval" }),
      );
      assert.equal(response.status, 204);
    }
    assert.deepEqual(lines, []);
    await fetch(base + CSP_REPORT_PATH, cspReport({ "effective-directive": "script-src", "blocked-uri": "eval" }));
    assert.deepEqual(lines, ["CSP violation: script-src blocked eval"]);
  });
});

test("the report budget refills after a minute", () => {
  const lines: string[] = [];
  let clock = 1_000_000;
  const handle = reportLogger(
    (line) => lines.push(line),
    () => clock,
  );
  const res = { status: () => res, end: () => res } as never;
  const report = { body: { "csp-report": { "effective-directive": "img-src", "blocked-uri": "data" } } } as never;
  for (let sent = 0; sent < REPORTS_PER_MINUTE + 5; sent += 1) handle(report, res);
  assert.equal(lines.length, REPORTS_PER_MINUTE + 1);
  clock += 59_999;
  handle(report, res);
  assert.equal(lines.length, REPORTS_PER_MINUTE + 1);
  clock += 1;
  handle(report, res);
  assert.deepEqual(lines.slice(REPORTS_PER_MINUTE), [DROPPED, "CSP violation: img-src blocked data"]);
});

test("index.ts installs the headers before any route, and keeps the vendor routes closed", () => {
  const source = readFileSync(new URL("./index.ts", import.meta.url), "utf8");
  const start = source.indexOf("async function startAdminApp");
  const routes = source.slice(source.indexOf("export function routeConsole"), start);
  const install = routes.indexOf("initSecurityHeaders(app, admin);");
  assert.ok(install > 0, "index.ts never installs the security headers");
  for (const later of ["closeApiDocs(app, CONSOLE_BASE_URL);", "app.use(", "initConsoleApi("]) {
    assert.ok(routes.indexOf(later) > install, `${later} must come after the security headers`);
  }
  const routed = source.indexOf("  routeConsole(app);\n", start);
  assert.ok(routed > start && source.indexOf("admin.express.serve(app);", start) > routed, "AdminForth's come first");
});
