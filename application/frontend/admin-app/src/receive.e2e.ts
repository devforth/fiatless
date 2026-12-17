// Run by TestTheReceiveDoorAnswersEachSeededRoleOverHTTP (backend internal/schemarules) against a real schema as
// fiatless_admin, over real HTTP with real sign-ins: the seeded roles as the console's start writes them, each asking for
// the treasury's address. Outside the npm test glob: it needs that database.
import http from "node:http";
import express from "express";
import AdminForth from "adminforth";
import { totpCode } from "./twoFactor.js";

// A stand-in for the backend's runtime catalog: the one asset the schema holds runs here. Its names are the console's reads.
const backendCalls: string[] = [];
const backend = http.createServer((req, res) => {
  backendCalls.push(String(req.url));
  req.resume();
  if (!String(req.url).startsWith("/api/v1/assets?")) {
    res.writeHead(404).end();
    return;
  }
  res.writeHead(200, { "content-type": "application/json" });
  res.end(
    JSON.stringify({
      data: [
        {
          id: process.env.PROBE_ASSET_ID,
          coin_id: process.env.PROBE_COIN_ID,
          network_id: process.env.PROBE_NETWORK_ID,
          symbol: "BTC",
          standard: "native",
        },
      ],
      next_cursor: null,
    }),
  );
});
await new Promise<void>((resolve) => backend.listen(0, "127.0.0.1", resolve));

const { admin, CONSOLE_CATALOG_INPUT } = await import("./index.js");
const { initReceiveApi } = await import("./api/receive.js");
// startAdminApp's backend: the stand-in above, with a key only the test knows.
(await import("./api/fiatless.js")).useBackend({
  url: `http://127.0.0.1:${(backend.address() as { port: number }).port}`,
  key: "console-service-key-for-the-test",
});
const { consoleRoleStore, seedConsoleRoles, seedRoleGrants } = await import("./seedRoles.js");

(admin.config.dataSources[0] as { url: string }).url = process.env.CONSOLE_DATABASE_URL!;
await admin.discoverDatabases();
// startAdminApp's seeding: the roles a fresh install holds.
const boot = await seedConsoleRoles(consoleRoleStore(admin), seedRoleGrants(CONSOLE_CATALOG_INPUT));

const sql = admin.resource("admin_users").dataConnector.client as {
  query(text: string, values?: unknown[]): Promise<{ rows: Record<string, unknown>[] }>;
};
const app = express();
app.use(express.json());
initReceiveApi(app, admin, "testnet");
admin.express.serve(app);
await new Promise<void>((resolve) => admin.express.listen(0, "127.0.0.1", () => resolve()));
const origin = `http://127.0.0.1:${((admin.express as unknown as { server: http.Server }).server.address() as { port: number }).port}`;

// A browser: a cookie jar and JSON bodies.
function browser() {
  const jar = new Map<string, string>();
  return async (path: string, body?: unknown): Promise<{ status: number; body: any }> => {
    const response = await fetch(`${origin}${path}`, {
      method: body === undefined ? "GET" : "POST",
      headers: { "content-type": "application/json", cookie: [...jar].map(([n, v]) => `${n}=${v}`).join("; ") },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    for (const line of response.headers.getSetCookie()) {
      const [pair] = line.split(";");
      const at = pair.indexOf("=");
      jar.set(pair.slice(0, at).trim(), pair.slice(at + 1).trim());
    }
    const text = await response.text();
    try {
      return { status: response.status, body: JSON.parse(text) };
    } catch {
      return { status: response.status, body: text };
    }
  };
}

// Each account as bootstrapAdminUser writes one, then a first sign-in: password, then its first authenticator.
async function signIn(role: string) {
  const email = `${role}@example.com`;
  await sql.query(
    `INSERT INTO public.admin_users (id, email, password_hash, role, created_at) VALUES ($1, $2, $3, $4, now())`,
    [crypto.randomUUID(), email, await AdminForth.Utils.generatePasswordHash("Probe-12345"), role],
  );
  const call = browser();
  await call("/admin/adminapi/v1/login", { username: email, password: "Probe-12345", rememberMe: false });
  const setup = await call("/admin/adminapi/v1/plugin/twofa/initSetup", {});
  const payload = JSON.parse(
    Buffer.from(String(setup.body?.totpJWT ?? "").split(".")[1] ?? "", "base64url").toString() || "{}",
  );
  if (payload.newSecret) {
    await call("/admin/adminapi/v1/plugin/twofa/confirmLogin", {
      code: totpCode(payload.newSecret, Math.floor(Date.now() / 30_000)),
    });
  }
  return call;
}

const result: Record<string, unknown> = { boot };
for (const role of ["observer", "merchant", "operator"]) {
  const call = await signIn(role);
  result[role] = {
    // The old reveal's query on a GET: the list alone, and no audit row.
    options: await call(`/admin/api/receive/options?coin_id=${process.env.PROBE_COIN_ID}`),
    address: await call("/admin/api/receive/address", { coin_id: process.env.PROBE_COIN_ID }),
  };
}
result.audits = (
  await sql.query(
    `SELECT actor_id, target_type, target_id, before_state, after_state, metadata FROM public.audit_events
    WHERE action = 'admin_console.treasury.receive' ORDER BY occurred_at, id`,
  )
).rows;
// Each sign-in above, as its account, through the console's own database login.
result.signIns = (
  await sql.query(
    `SELECT actor_id, metadata->>'actor_account_id' = target_id AS own FROM public.audit_events
    WHERE action = 'admin_console.admin_users.sign_in' ORDER BY occurred_at, id`,
  )
).rows;
result.backendCalls = backendCalls;

console.log("PROBE_RESULT " + JSON.stringify(result));
process.exit(0);
