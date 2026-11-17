// Run by TestAPlantedRolePlaceholderGrantsNothingAcrossARestart (backend internal/schemaupgrade) against a real
// schema as fiatless_admin, over real HTTP with real sign-ins, in two processes: PROBE_PHASE=plant on a running
// console, then PROBE_PHASE=restart, which starts like startAdminApp. Outside the npm test glob: it needs that database.
import http from "node:http";
import express from "express";
import AdminForth from "adminforth";
import { totpCode } from "./twoFactor.js";

// A stand-in for the Fiatless backend: records every call the console proxies to it.
const backendCalls: { method: string; url: string }[] = [];
const backend = http.createServer((req, res) => {
  backendCalls.push({ method: String(req.method), url: String(req.url) });
  req.resume();
  res.writeHead(201, { "content-type": "application/json" });
  res.end(JSON.stringify({ id: "11111111-2222-4333-8444-555555555555", status: "queued" }));
});
await new Promise<void>((resolve) => backend.listen(0, "127.0.0.1", resolve));
process.env.FIATLESS_BASE_URL = `http://127.0.0.1:${(backend.address() as { port: number }).port}`;
process.env.FIATLESS_API_KEY = "console-service-key-for-the-test";

const { admin, CONSOLE_CATALOG_INPUT } = await import("./index.js");
const { initInternalApi } = await import("./api/fiatless.js");
const { consoleRoleStore, seedConsoleRoles, seedRoleGrants } = await import("./seedRoles.js");
const { SEED_PLACEHOLDER_LABEL } = await import("./resources/admin_roles.js");

(admin.config.dataSources[0] as { url: string }).url = process.env.CONSOLE_DATABASE_URL!;
await admin.discoverDatabases();
const result: Record<string, unknown> = {};
if (process.env.PROBE_PHASE === "restart") {
  // startAdminApp's seeding: every console start runs it.
  result.boot = await seedConsoleRoles(consoleRoleStore(admin), seedRoleGrants(CONSOLE_CATALOG_INPUT));
}

const sql = admin.resource("admin_roles").dataConnector.client as {
  query(text: string, values?: unknown[]): Promise<{ rows: Record<string, unknown>[] }>;
};
const app = express();
app.use(express.json());
initInternalApi(app, admin);
admin.express.serve(app);
await new Promise<void>((resolve) => admin.express.listen(0, "127.0.0.1", () => resolve()));
const origin = `http://127.0.0.1:${((admin.express as unknown as { server: http.Server }).server.address() as { port: number }).port}`;

// A browser: a cookie jar and JSON bodies.
function browser(initial: [string, string][] = []) {
  const jar = new Map<string, string>(initial);
  const call = async (path: string, body?: unknown): Promise<{ status: number; body: any }> => {
    const response = await fetch(`${origin}${path}`, {
      method: body === undefined ? "GET" : "POST",
      headers: { "content-type": "application/json", cookie: [...jar].map(([n, v]) => `${n}=${v}`).join("; ") },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    for (const line of response.headers.getSetCookie()) {
      const [pair] = line.split(";");
      const at = pair.indexOf("=");
      const name = pair.slice(0, at).trim();
      const value = pair.slice(at + 1).trim();
      if (value === "" || /Expires=Thu, 01 Jan 1970/i.test(line)) jar.delete(name);
      else jar.set(name, value);
    }
    const text = await response.text();
    let parsed: unknown = text;
    try {
      parsed = JSON.parse(text);
    } catch {
      // keep the text
    }
    return { status: response.status, body: parsed };
  };
  return { call, jar };
}

// A first sign-in: password, then the account's first authenticator, set up by whoever holds the password.
async function signIn(email: string, password: string) {
  const b = browser();
  await b.call("/admin/adminapi/v1/login", { username: email, password, rememberMe: false });
  const setup = await b.call("/admin/adminapi/v1/plugin/twofa/initSetup", {});
  const payload = JSON.parse(Buffer.from(String(setup.body?.totpJWT ?? "").split(".")[1] ?? "", "base64url").toString() || "{}");
  // A refused sign-in leaves no session, which the next call reports.
  if (payload.newSecret) {
    // RFC 6238, as the console checks codes: node-2fa's generateToken drops a leading zero.
    const code = totpCode(payload.newSecret, Math.floor(Date.now() / 30_000));
    await b.call("/admin/adminapi/v1/plugin/twofa/confirmLogin", { code });
  }
  return b;
}

const api = "/admin/adminapi/v1";
const create = (resourceId: string, record: Record<string, unknown>) => ({ resourceId, requiredColumnsToSkip: [], record });
const payout = (call: ReturnType<typeof browser>["call"]) =>
  call("/admin/api/withdrawals", {
    submission_id: crypto.randomUUID(),
    asset_id: "b0000000-0000-4000-8000-000000000001",
    amount: "250000",
    destination: { type: "address", address: "0x000000000000000000000000000000000000dEaD" },
    fee_policy: "fast",
    reason: "test",
  });
const role = async (name: string) =>
  (await sql.query(`SELECT label, permissions FROM public.admin_roles WHERE name = $1`, [name])).rows[0] ?? null;

if (process.env.PROBE_PHASE === "plant") {
  // Only the bootstrap account is written directly, as bootstrapAdminUser does; the rest goes through the console.
  await sql.query(`INSERT INTO public.admin_users (id, email, password_hash, role, created_at)
                   VALUES ('a0000000-0000-4000-8000-000000000001', 'owner@example.com', $1, 'security_admin', now())`,
    [await AdminForth.Utils.generatePasswordHash("Owner-12345")]);
  const owner = await signIn("owner@example.com", "Owner-12345");
  result.accessRole = (await owner.call(`${api}/create_record`, create("admin_roles", {
    name: "access_admin", label: "Accounts and roles only",
    permissions: ["admin_roles:list", "admin_roles:show", "admin_roles:create", "admin_roles:delete",
      "admin_users:list", "admin_users:show", "admin_users:create"],
  }))).body;
  result.accessAccount = (await owner.call(`${api}/create_record`,
    create("admin_users", { email: "access@example.com", role: "access_admin", password: "Access-12345" }))).body;

  const access = await signIn("access@example.com", "Access-12345");
  result.accessPayout = await payout(access.call);
  result.deleteObserver = (await access.call(`${api}/delete_record`, { resourceId: "admin_roles", primaryKey: "observer" })).body;
  result.createPlaceholder = (await access.call(`${api}/create_record`,
    create("admin_roles", { name: "planted", label: SEED_PLACEHOLDER_LABEL, permissions: [] }))).body;
  result.createDecoy = (await access.call(`${api}/create_record`,
    create("admin_roles", { name: "decoy", label: "Seeded at version 19 from an existing account", permissions: [] }))).body;
  // merchant was planted before the fence: an account put in it while it holds nothing passes the ceiling.
  result.createMule = (await access.call(`${api}/create_record`,
    create("admin_users", { email: "mule@example.com", role: "merchant", password: "Mule-123456" }))).body;
  const mule = await signIn("mule@example.com", "Mule-123456");
  result.mulePayout = await payout(mule.call);
  result.muleJar = [...mule.jar];
} else if (process.env.PROBE_PHASE === "restart") {
  // The mule's session lives in admin_console_sessions, so it outlives the process.
  result.mulePayout = await payout(browser(JSON.parse(process.env.PROBE_MULE_JAR ?? "[]")).call);
} else {
  throw new Error(`PROBE_PHASE ${process.env.PROBE_PHASE}`);
}
for (const name of ["merchant", "observer", "planted", "decoy"]) result[name] = await role(name);
result.backendCalls = backendCalls;

console.log("PROBE_RESULT " + JSON.stringify(result));
process.exit(0);
