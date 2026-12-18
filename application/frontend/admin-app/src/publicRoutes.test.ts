// What the assembled console answers without a session: its own routes, AdminForth's and every plugin's, with no
// authorize in front of them. An upgrade that adds one fails here before the console serves it.
import assert from "node:assert/strict";
import test from "node:test";
import express from "express";

type Layer = {
  route?: { path: string | string[]; methods: Record<string, boolean>; stack: { handle: object }[] };
  rawPath?: unknown;
  slash: boolean;
  name: string;
  handle: object & { stack?: Layer[] };
};

// Each open route in the order Express tries it; middleware every request passes shows its function's name.
const OPEN: readonly string[] = [
  "USE * <anonymous>", // securityHeaders.ts: headers and cookie flags
  "POST /admin/api/csp-report", // securityHeaders.ts: the browser's CSP reports, from the sign-in page too
  "USE /admin/api-docs|/admin/api/v1/openapi.json|/admin/adminapi/v1/aggregate <anonymous>", // closedRoutes.ts: 404
  "USE * <anonymous>", // consoleAudit.ts auditSources
  "USE /admin/api <anonymous>", // route.ts sameOriginWrites
  "USE * jsonParser", // index.ts parseJsonBodies
  "USE * <anonymous>", // its refusal of a body that is not JSON
  "USE * <anonymous>", // AdminForth's request context
  "POST /admin/adminapi/v1/login",
  "POST /admin/adminapi/v1/logout",
  "GET /admin/adminapi/v1/get_login_form_config",
  "GET /admin/adminapi/v1/get_config",
  // twoFactor.ts SIGN_IN_PATHS and firstPassword.ts: the steps of a sign-in, before any session
  "POST /admin/adminapi/v1/plugin/twofa/initSetup",
  "POST /admin/adminapi/v1/plugin/twofa/confirmLogin",
  "GET /admin/adminapi/v1/plugin/twofa/skip-allow",
  "POST /admin/adminapi/v1/first-password",
  // @adminforth/mcp: OAuth discovery and sign-in for an AI client, and its endpoint, which checks its own credential
  "GET /admin/adminapi/v1/mcp/oauth-protected-resource",
  "GET /admin/adminapi/v1/mcp/.well-known/openid-configuration",
  "GET /admin/adminapi/v1/mcp/oauth/jwks",
  "GET /admin/adminapi/v1/mcp/oauth/authorize",
  "GET /.well-known/oauth-protected-resource/admin/adminapi/v1/mcp",
  "GET /.well-known/oauth-authorization-server/admin/adminapi/v1/mcp",
  "POST /admin/adminapi/v1/mcp/oauth/token",
  "POST /admin/adminapi/v1/mcp",
  "GET /admin/adminapi/v1/mcp",
  // The SPA and its files
  "GET /admin/assets/*splat",
  "GET /admin{*splat}",
  "USE * <anonymous>", // index.ts answerFailures
];

test("the assembled console, assistant on, answers without a session on exactly the pinned routes", async () => {
  process.env.ANTHROPIC_API_KEY = "test-not-a-key";
  const { admin, routeConsole, answerFailures } = await import("./index.js");
  const guarded = new WeakSet<object>();
  const authorize = admin.express.authorize.bind(admin.express);
  admin.express.authorize = ((handler: Parameters<typeof authorize>[0]) => {
    const wrapped = authorize(handler);
    guarded.add(wrapped);
    return wrapped;
  }) as typeof admin.express.authorize;
  const app = express();
  routeConsole(app);
  admin.express.serve(app);
  answerFailures(app);

  const open: string[] = [];
  const walk = (stack: Layer[], prefix: string) => {
    for (const layer of stack) {
      const at = layer.slash ? prefix : `${prefix}${[layer.rawPath].flat().join("|")}`;
      if (layer.route) {
        if (layer.route.stack.some((step) => guarded.has(step.handle))) continue;
        const methods = Object.keys(layer.route.methods).filter((method) => layer.route!.methods[method]);
        open.push(`${methods.join(",").toUpperCase()} ${at}`);
      } else if (layer.handle.stack) walk(layer.handle.stack, at);
      else if (!guarded.has(layer.handle)) open.push(`USE ${at || "*"} ${layer.name}`);
    }
  };
  walk((app as unknown as { router: { stack: Layer[] } }).router.stack, "");
  assert.deepEqual(open, OPEN);
});
