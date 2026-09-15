import assert from "node:assert/strict";
import test from "node:test";

import { CONSOLE_API_BASE, proxyToFiatless } from "./fiatless.js";
import { initWithdrawalsApi } from "./withdrawals.js";

process.env.FIATLESS_API_KEY = "console-service-key";

/** The withdrawal form reads the two catalogs; queueing the money is a door. */
const REFERENCE_READ = "custom:reference.read";
const WITHDRAWALS_CREATE = "custom:withdrawals.create";

/**
 * A session the way the authorize hook hands it to a gate: `permissions` is the
 * flat list of keys every gate reads, and `dbUser.role` is only what the audit
 * row records.
 */
const session = (role: unknown, permissions: string[]) => ({
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role },
  permissions,
});

/** Holds both keys: may fill the form in and queue what it produces. */
const humanSession = session("operator", [REFERENCE_READ, WITHDRAWALS_CREATE]);
/** Holds the catalog key only, which is all the two GETs ask for. */
const catalogReader = session("observer", [REFERENCE_READ]);
const SUBMISSION_ID = "5e2d1f8a-3c4b-4d6e-8f90-1a2b3c4d5e6f";
const ASSET_ID = "311d52dc-f56b-40b3-b77d-b68fab806e29";
const ADDRESS = "TVjsyZ7fYF3qLF6BQgPmTEZy1xrNNyVAAA";
const submission = () => ({
  submission_id: SUBMISSION_ID,
  asset_id: ASSET_ID,
  amount: "125.500000",
  destination: { type: "address", address: ADDRESS, tag: "" },
  fee_policy: "normal",
  reason: "payout batch 7",
});
const queued = { id: "c17401b0-2256-438c-b9fd-4b860c9216a7", status: "queued" };

type Handler = (req: unknown, res: unknown) => Promise<void>;
type Route = { method: string; path: string; handler: Handler };
type Sent = { url: string; method: string; headers: Record<string, string>; body: unknown };

/** The console wired to a fake express app, a fake audit sink and a fake backend. */
function consoleWith(
  options: { audit?: { ok: boolean; error?: string }; backend?: () => Response } = {},
) {
  const routes: Route[] = [];
  const rows: Array<Record<string, unknown>> = [];
  const order: string[] = [];
  const requests: Sent[] = [];
  const app = {
    get: (path: string, handler: Handler) => routes.push({ method: "GET", path, handler }),
    post: (path: string, handler: Handler) => routes.push({ method: "POST", path, handler }),
  };
  const admin = {
    express: { authorize: (handler: Handler) => handler },
    resource(id: string) {
      assert.equal(id, "audit_events");
      return {
        async create(record: Record<string, unknown>) {
          rows.push(record);
          order.push("audit");
          return options.audit ?? { ok: true };
        },
      };
    },
  };
  initWithdrawalsApi(app as never, admin as never);
  const backend = async (url: string | URL | Request, init?: RequestInit) => {
    order.push("backend");
    requests.push({
      url: String(url),
      method: String(init?.method),
      headers: { ...(init?.headers as Record<string, string>) },
      body: typeof init?.body === "string" ? JSON.parse(init.body) : init?.body,
    });
    if (options.backend) return options.backend();
    return new Response(JSON.stringify(queued), {
      status: 202,
      headers: { "content-type": "application/json" },
    });
  };
  return { routes, rows, order, requests, backend };
}

function response() {
  const captured: { status: number; body: unknown; headers: Record<string, unknown> } = {
    status: 200,
    body: undefined,
    headers: {},
  };
  const res = {
    status(code: number) {
      captured.status = code;
      return res;
    },
    json(body: unknown) {
      captured.body = body;
      return res;
    },
    setHeader(name: string, value: unknown) {
      captured.headers[name.toLowerCase()] = value;
      return res;
    },
    send(body: unknown) {
      captured.body = Buffer.isBuffer(body) ? JSON.parse(body.toString("utf8")) : body;
      return res;
    },
    end() {
      return res;
    },
  };
  return { captured, res };
}

async function call(
  c: ReturnType<typeof consoleWith>,
  route: Route,
  req: Record<string, unknown>,
) {
  const { captured, res } = response();
  const realFetch = globalThis.fetch;
  globalThis.fetch = c.backend as typeof fetch;
  try {
    await route.handler(req, res);
  } finally {
    globalThis.fetch = realFetch;
  }
  return captured;
}

const post = (c: ReturnType<typeof consoleWith>, body: unknown, session: unknown = humanSession) =>
  call(c, c.routes.find((r) => r.method === "POST")!, { adminUser: session, body });

test("the withdrawal routes sit under the console prefix, and only the money route needs custom:withdrawals.create", async () => {
  const c = consoleWith();
  assert.deepEqual(
    c.routes.map((r) => `${r.method} ${r.path}`).sort(),
    [`GET ${CONSOLE_API_BASE}/assets`, `GET ${CONSOLE_API_BASE}/networks`, `POST ${CONSOLE_API_BASE}/withdrawals`],
  );
  for (const route of c.routes) assert.ok(route.path.startsWith("/admin/"), route.path);

  // Reading the catalogs the form is built from does not imply queueing money:
  // a session holding only custom:reference.read is refused, as is one that
  // holds nothing and one that carries no permissions array at all.
  for (const refused of [
    catalogReader,
    session("superadmin", []),
    { dbUser: { id: "u", email: "nobody@example.com", role: undefined } },
  ]) {
    const answer = await post(c, submission(), refused);
    assert.equal(answer.status, 403, String(refused.dbUser.role));
    assert.deepEqual(answer.body, { error: `Your role does not hold ${WITHDRAWALS_CREATE}` });
  }
  assert.deepEqual(c.rows, [], "a refused session still wrote evidence");
  assert.deepEqual(c.requests, [], "a refused session still reached the backend");

  // The same session may still read the catalogs: they are the reference feed,
  // which every screen reads, and are gated on custom:reference.read alone.
  const assets = c.routes.find((r) => r.path.endsWith("/assets"))!;
  const read = await call(c, assets, { adminUser: catalogReader, query: {} });
  assert.equal(read.status, 202, `a session holding ${REFERENCE_READ} could not read the asset catalog`);
});

test("evidence is written before the backend is called and carries every field", async () => {
  const c = consoleWith();
  const outcome = await post(c, submission());
  assert.equal(outcome.status, 202);
  assert.deepEqual(outcome.body, queued);
  assert.deepEqual(c.order, ["audit", "backend"]);
  assert.equal(c.rows.length, 1);
  const row = c.rows[0];
  assert.equal(row.action, "admin_console.withdrawals.create");
  assert.equal(row.target_type, "withdrawal");
  assert.equal(row.target_id, SUBMISSION_ID);
  assert.equal(row.actor_id, "ops@example.com");
  assert.deepEqual(row.after_state, {
    idempotency_key: SUBMISSION_ID,
    source: "treasury",
    asset_id: ASSET_ID,
    amount: "125.500000",
    destination: { type: "address", address: ADDRESS, tag: null },
    fee_policy: "normal",
    reason: "payout batch 7",
  });
});

test("when the evidence cannot be written, the backend is never called", async () => {
  const c = consoleWith({ audit: { ok: false, error: "permission denied for table audit_events" } });
  const outcome = await post(c, submission());
  assert.equal(outcome.status, 503);
  assert.match(String((outcome.body as { error: string }).error), /permission denied/);
  assert.deepEqual(c.order, ["audit"]);
});

test("the backend receives exactly the contract's request, with the key in the header", async () => {
  const c = consoleWith();
  await post(c, submission());
  assert.equal(c.requests.length, 1);
  const request = c.requests[0];
  assert.equal(new URL(request.url).pathname, "/api/v1/withdrawals");
  assert.equal(request.method, "POST");
  assert.deepEqual(request.headers, {
    Authorization: "Bearer console-service-key",
    "Content-Type": "application/json",
    "Idempotency-Key": SUBMISSION_ID,
  });
  // The amount is the operator's string, not normalized here and never a
  // Number; the console's own fields do not cross; the tag is absent, not null.
  assert.deepEqual(request.body, {
    source: "treasury",
    asset_id: ASSET_ID,
    amount: "125.500000",
    destination: { type: "address", address: ADDRESS },
    fee_policy: "normal",
  });

  const tagged = consoleWith();
  await post(tagged, {
    ...submission(),
    destination: { type: "address", address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH", tag: "12345" },
  });
  assert.deepEqual((tagged.requests[0].body as { destination: unknown }).destination, {
    type: "address",
    address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH",
    tag: 12345,
  });
});

test("a retry of the same submission carries the same key; a new submission a new one; none is minted here", async () => {
  const c = consoleWith();
  await post(c, submission());
  // The double-click, or the retry after a lost response.
  await post(c, submission());
  assert.equal(c.requests.length, 2);
  assert.equal(c.requests[0].headers["Idempotency-Key"], SUBMISSION_ID);
  assert.equal(c.requests[1].headers["Idempotency-Key"], SUBMISSION_ID);
  assert.deepEqual(c.requests[0].body, c.requests[1].body);
  // Both attempts are evidenced, and each row names the key it went out under.
  assert.deepEqual(
    c.rows.map((row) => (row.after_state as { idempotency_key: string }).idempotency_key),
    [SUBMISSION_ID, SUBMISSION_ID],
  );

  const other = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d";
  await post(c, { ...submission(), submission_id: other });
  assert.equal(c.requests[2].headers["Idempotency-Key"], other);

  // A submission without a key is refused before evidence or money: minting
  // one here would give the retry property back to chance.
  for (const missing of [undefined, "", "not-a-uuid", 42]) {
    const outcome = await post(c, { ...submission(), submission_id: missing });
    assert.equal(outcome.status, 400, JSON.stringify(missing));
  }
  assert.equal(c.requests.length, 3);
  assert.equal(c.rows.length, 3);
});

test("what the backend refuses reaches the operator as written, and a lost backend is a 502", async () => {
  const refusal = {
    error: { code: "asset_unavailable", message: "asset is not enabled for withdrawal" },
    request_id: "r-1",
  };
  const refusing = consoleWith({
    backend: () =>
      new Response(JSON.stringify(refusal), { status: 422, headers: { "content-type": "application/json" } }),
  });
  const outcome = await post(refusing, submission());
  assert.equal(outcome.status, 422);
  assert.deepEqual(outcome.body, refusal);

  const unreachable = consoleWith({
    backend: () => {
      throw new TypeError("fetch failed");
    },
  });
  const lost = await post(unreachable, submission());
  assert.equal(lost.status, 502);
  // The attempt is still on record: the backend may well have received it.
  assert.equal(unreachable.rows.length, 1);
});

test("the amount is refused at the boundary when float-shaped, and never converted", async () => {
  const c = consoleWith();
  for (const amount of [125.5, "1e3", "-1", "01", ".5", "12,5", "0", "", null]) {
    const outcome = await post(c, { ...submission(), amount });
    assert.equal(outcome.status, 400, JSON.stringify(amount));
  }
  assert.deepEqual(c.requests, []);
  assert.deepEqual(c.rows, []);
});

test("the catalog reads forward only the paging parameters", async () => {
  const c = consoleWith();
  const route = c.routes.find((r) => r.method === "GET" && r.path.endsWith("/assets"))!;
  const outcome = await call(c, route, {
    adminUser: humanSession,
    query: { cursor: "abc", limit: "100", state: "active", evil: "1" },
  });
  const url = new URL(c.requests[0].url);
  assert.equal(url.pathname, "/api/v1/assets");
  assert.deepEqual([...url.searchParams.entries()], [["cursor", "abc"], ["limit", "100"]]);
  assert.equal(c.requests[0].method, "GET");
  assert.equal(outcome.headers["cache-control"], "no-store");
  assert.equal(c.rows.length, 0, "a read wrote evidence");
});

test("an extra header cannot replace the service credential or the content type", async () => {
  const c = consoleWith();
  const { captured, res } = response();
  const realFetch = globalThis.fetch;
  globalThis.fetch = c.backend as typeof fetch;
  try {
    await proxyToFiatless({ body: {} }, res as never, "/api/v1/withdrawals", "POST", {
      Authorization: "Bearer stolen",
      "Content-Type": "text/plain",
      "Idempotency-Key": SUBMISSION_ID,
    });
  } finally {
    globalThis.fetch = realFetch;
  }
  assert.equal(captured.status, 202);
  assert.deepEqual(c.requests[0].headers, {
    Authorization: "Bearer console-service-key",
    "Content-Type": "application/json",
    "Idempotency-Key": SUBMISSION_ID,
  });
});
