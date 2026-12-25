import test from "node:test";
import assert from "node:assert/strict";

import { harness, session, type Row } from "./testHarness.js";
import { DELIVERY_PAGE, catalogOf, deliveriesRequest, initWebhooksApi, webhookCatalog } from "./webhooks.js";
import { WEBHOOK_READ_KEYS } from "../permissions.js";
import { WEBHOOK_DOORS } from "../../custom/shared/webhooks.js";

const ENDPOINT = "4d1f8e2a-6b3c-4a5d-9e7f-1a2b3c4d5e6f";
const DELIVERY = "7a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d";
const READ = "custom:webhooks.read";
const MANAGE = "custom:webhooks.manage";
const PRIVATE = "custom:webhooks.private_addresses";
const SECRET = `whsec_${"A".repeat(43)}=`;

const endpoint = (id: string, status: string, url = "https://shop.example/hooks") => ({
  id,
  url,
  description: null,
  status,
  events: null,
  created_at: "2026-11-21T10:00:00Z",
  updated_at: "2026-11-21T10:00:00Z",
});
const page = (data: unknown[], next: string | null = null) => ({ data, next_cursor: next });
const delivery = {
  id: DELIVERY,
  endpoint_id: ENDPOINT,
  status: "failed",
  attempt_count: 12,
  last_status_code: 500,
  last_error_code: "endpoint_rejected",
  last_attempt_at: "2026-11-21T10:00:00Z",
  next_attempt_at: null,
  completed_at: "2026-11-21T10:00:00Z",
  replayed_from_delivery_id: null,
  created_at: "2026-11-21T09:00:00Z",
  updated_at: "2026-11-21T10:00:00Z",
  event: { id: "0b8f7c0e-1f2a-4d3b-9c4d-5e6f7a8b9c0d", type: "payout.failed", occurred_at: "2026-11-21T09:00:00Z" },
};

// The backend's answers by method and path, a call to any other unexpected.
function webhooks() {
  const answers: Record<string, { status: number; body: unknown }> = {
    "GET /api/v1/webhook-endpoints": { status: 200, body: page([endpoint(ENDPOINT, "active")]) },
    "POST /api/v1/webhook-endpoints": { status: 201, body: { ...endpoint(ENDPOINT, "active"), secret: SECRET } },
    [`POST /api/v1/webhook-endpoints/${ENDPOINT}`]: { status: 200, body: endpoint(ENDPOINT, "active") },
    [`POST /api/v1/webhook-endpoints/${ENDPOINT}/rotate-secret`]: {
      status: 200,
      body: { ...endpoint(ENDPOINT, "active"), secret: SECRET },
    },
    [`POST /api/v1/webhook-endpoints/${ENDPOINT}/disable`]: { status: 200, body: endpoint(ENDPOINT, "disabled") },
    "GET /api/v1/webhook-deliveries": { status: 200, body: page([delivery], "next-page") },
    [`POST /api/v1/webhook-deliveries/${DELIVERY}/replay`]: {
      status: 201,
      body: { ...delivery, id: ENDPOINT, status: "pending" },
    },
    "GET /api/v1/admin/webhooks/private-addresses": {
      status: 200,
      body: { block_private_addresses: true, allowlist: ["10.0.0.0/8"] },
    },
    "POST /api/v1/admin/webhooks/private-addresses": {
      status: 200,
      body: { block_private_addresses: false, allowlist: ["10.0.0.5/32"] },
    },
  };
  const h = harness(initWebhooksApi, {
    backend: ({ method, url }) => {
      const answer = answers[`${method} ${url.pathname}`];
      return answer && Response.json(answer.body, { status: answer.status });
    },
  });
  return Object.assign(h, { answers });
}

const R = {
  page: "GET /webhooks",
  deliveries: "GET /webhooks/deliveries",
  add: "POST /webhooks/endpoints",
  events: "POST /webhooks/endpoints/:id/events",
  rotate: "POST /webhooks/endpoints/:id/rotate-secret",
  disable: "POST /webhooks/endpoints/:id/disable",
  replay: "POST /webhooks/deliveries/:id/replay",
  setting: "POST /webhooks/private-addresses",
};
const WRITES: Record<string, Row> = {
  [R.add]: { body: { url: "https://shop.example/hooks", events: null } },
  [R.events]: { params: { id: ENDPOINT }, body: { events: ["payout.failed"] } },
  [R.rotate]: { params: { id: ENDPOINT } },
  [R.disable]: { params: { id: ENDPOINT } },
  [R.replay]: { params: { id: DELIVERY } },
};

test("the pages' copy of the read keys is the server's", () => {
  assert.deepEqual(Object.values(WEBHOOK_DOORS), [...WEBHOOK_READ_KEYS]);
});

test("the private-address setting is its own key's: the seeded operator's and merchant's keys cannot change it", async () => {
  const h = webhooks();
  const body = { block_private_addresses: false, allowlist: ["10.0.0.5"] };
  const refused = await h.call(R.setting, { adminUser: session([READ, MANAGE, "custom:blockchains.configure"]), body });
  assert.equal(refused.status, 403);
  assert.deepEqual(refused.body, { error: `Your role does not hold ${PRIVATE}` });
  assert.deepEqual(h.order, []);

  const reply = await h.call(R.setting, {
    adminUser: session([PRIVATE]),
    body: { ...body, allowlist: [" 10.0.0.5 "] },
  });
  assert.equal(reply.status, 200);
  assert.deepEqual(h.order, ["audit", "backend"]);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.webhook_private_addresses.configure");
  assert.equal(row.actor_id, "ops@example.com");
  assert.deepEqual(row.after_state, body);
  assert.deepEqual(
    [h.fetched[0].method, h.fetched[0].url.pathname, h.fetched[0].body],
    ["POST", "/api/v1/admin/webhooks/private-addresses", body],
  );
  for (const bad of [
    { block_private_addresses: "no", allowlist: [] },
    { block_private_addresses: true },
    { ...body, extra: 1 },
  ]) {
    assert.equal(
      (await h.call(R.setting, { adminUser: session([PRIVATE]), body: bad })).status,
      400,
      JSON.stringify(bad),
    );
  }
  assert.equal(h.audited.length, 1, "a malformed setting reached the audit trail");
});

test("an endpoint is added after its audit row names the person: url, description and events only, the secret passed on uncached", async () => {
  const h = webhooks();
  const reply = await h.call(R.add, {
    adminUser: session([MANAGE]),
    body: { url: "https://shop.example/hooks", description: "", events: ["payout.failed"] },
  });
  assert.equal(reply.status, 201);
  assert.equal(reply.headers["Cache-Control"], "no-store");
  assert.deepEqual(h.order, ["audit", "backend"]);
  const row = h.audited[0];
  assert.equal(row.action, "admin_console.webhook_endpoint.register");
  assert.equal(row.target_type, "webhook_endpoint");
  assert.deepEqual(row.after_state, { url: "https://shop.example/hooks", description: "", events: ["payout.failed"] });
  assert.ok(!JSON.stringify(row).includes("whsec_"), "a secret reached the audit trail");
  // RegisterWebhookEndpointRequest takes no null description, so an empty one is left out.
  assert.deepEqual(
    [h.fetched[0].method, h.fetched[0].url.pathname, h.fetched[0].body],
    ["POST", "/api/v1/webhook-endpoints", { url: "https://shop.example/hooks", events: ["payout.failed"] }],
  );
  assert.equal(reply.body.secret, SECRET);

  // The URL of an active endpoint: 200 and no secret, as the backend answered.
  h.answers["POST /api/v1/webhook-endpoints"] = { status: 200, body: endpoint(ENDPOINT, "active") };
  const again = await h.call(R.add, {
    adminUser: session([MANAGE]),
    body: { url: "https://shop.example/hooks", events: null },
  });
  assert.equal(again.status, 200);
  assert.equal(again.body.secret, undefined);
});

test("an empty event set is refused at the door, before the audit trail and the backend", async () => {
  const h = webhooks();
  for (const [route, req] of [
    [R.add, { body: { url: "https://shop.example/hooks", events: [] } }],
    [R.events, { params: { id: ENDPOINT }, body: { events: [] } }],
  ] as const) {
    const reply = await h.call(route, { ...req, adminUser: session([MANAGE]) });
    assert.equal(reply.status, 400, route);
    assert.deepEqual(reply.body, { error: "Choose an event" }, route);
  }
  assert.deepEqual(h.order, []);
});

test("a change names its endpoint or delivery, and a path that is not an id never reaches the backend", async () => {
  const h = webhooks();
  for (const [route, action, target, path] of [
    [R.events, "admin_console.webhook_endpoint.update", "webhook_endpoint", `/api/v1/webhook-endpoints/${ENDPOINT}`],
    [
      R.rotate,
      "admin_console.webhook_endpoint.rotate_secret",
      "webhook_endpoint",
      `/api/v1/webhook-endpoints/${ENDPOINT}/rotate-secret`,
    ],
    [
      R.disable,
      "admin_console.webhook_endpoint.disable",
      "webhook_endpoint",
      `/api/v1/webhook-endpoints/${ENDPOINT}/disable`,
    ],
    [
      R.replay,
      "admin_console.webhook_delivery.replay",
      "webhook_delivery",
      `/api/v1/webhook-deliveries/${DELIVERY}/replay`,
    ],
  ] as const) {
    const before = h.audited.length;
    const req = WRITES[route] as { params: { id: string } };
    const reply = await h.call(route, {
      ...req,
      params: { id: req.params.id.toUpperCase() },
      adminUser: session([MANAGE]),
    });
    assert.ok(reply.status === 200 || reply.status === 201, route);
    assert.equal(reply.headers["Cache-Control"], "no-store", route);
    assert.deepEqual(
      [h.audited[before].action, h.audited[before].target_type, h.audited[before].target_id],
      [action, target, req.params.id],
    );
    assert.equal(h.fetched.at(-1)!.url.pathname, path);
    for (const id of ["", "not-an-id", `${req.params.id}/../../payouts`]) {
      assert.equal(
        (await h.call(route, { ...req, params: { id }, adminUser: session([MANAGE]) })).status,
        400,
        `${route} ${id}`,
      );
    }
    assert.equal(h.audited.length, before + 1, route);
  }
  // Only the events go to the update: the endpoint's URL and description stay as they are.
  assert.deepEqual(h.fetched[0].body, { events: ["payout.failed"] });
  // A rotation's new secret is passed on, as the backend answered it.
  const rotated = await h.call(R.rotate, { ...WRITES[R.rotate], adminUser: session([MANAGE]) });
  assert.equal(rotated.body.secret, SECRET);
});

test("the pages read by any one of the three keys: endpoints, the catalog the backend generates and the setting", async () => {
  const h = webhooks();
  h.answers["GET /api/v1/webhook-endpoints"] = { status: 200, body: page([endpoint(ENDPOINT, "active")], "more") };
  for (const permissions of [["custom:balances.read", "page:/webhooks"], []]) {
    const reply = await h.call(R.page, { adminUser: session(permissions) });
    assert.equal(reply.status, 403);
    assert.deepEqual(reply.body, { error: `Your role does not hold any of ${READ}, ${MANAGE}, ${PRIVATE}` });
  }
  assert.equal(h.fetched.length, 0, "a refused read reached the backend");
  for (const key of [READ, MANAGE, PRIVATE]) {
    const reply = await h.call(R.page, { adminUser: session([key]) });
    assert.equal(reply.status, 200, key);
    assert.equal(reply.body.endpoints.length, 2, "the active and the disabled page");
    assert.equal(reply.body.more_disabled, true);
    assert.deepEqual(reply.body.private_addresses, { block: true, allowlist: ["10.0.0.0/8"] });
    assert.deepEqual(reply.body.catalog, webhookCatalog());
  }
  assert.deepEqual(
    h.fetched
      .slice(0, 3)
      .map(({ method, url }) => `${method} ${url.pathname}${url.search}`)
      .sort(),
    [
      "GET /api/v1/admin/webhooks/private-addresses",
      "GET /api/v1/webhook-endpoints?status=active&limit=100",
      "GET /api/v1/webhook-endpoints?status=disabled&limit=100",
    ],
  );
  // A refused read answers as the backend did, never a page missing its endpoints.
  h.answers["GET /api/v1/admin/webhooks/private-addresses"] = {
    status: 403,
    body: { error: { code: "permission_denied", message: "no" } },
  };
  assert.equal((await h.call(R.page, { adminUser: session([READ]) })).status, 403);
});

test("the deliveries page sends only its filter, event and cursor, as the backend's query", async () => {
  const h = webhooks();
  const reply = await h.call(R.deliveries, {
    adminUser: session([READ]),
    query: { filter: "retrying", event: "payout.failed", cursor: "c1" },
  });
  assert.equal(reply.status, 200);
  assert.deepEqual(reply.body, {
    rows: [
      {
        id: DELIVERY,
        endpoint_id: ENDPOINT,
        status: "failed",
        attempts: 12,
        last_code: 500,
        last_error: "endpoint_rejected",
        next_attempt_at: null,
        created_at: "2026-11-21T09:00:00Z",
        event: { id: delivery.event.id, type: "payout.failed" },
      },
    ],
    next: "next-page",
  });
  assert.equal(h.fetched[0].url.search, `?limit=${DELIVERY_PAGE}&status=pending&event_type=payout.failed&cursor=c1`);
  const types = webhookCatalog().event_types;
  assert.equal(
    deliveriesRequest({ event: "endpoint.test" }, types)?.toString(),
    `limit=${DELIVERY_PAGE}&event_type=endpoint.test`,
  );
  for (const query of [
    { filter: "superseded" },
    { event: "sweep.settled" },
    { status: "failed" },
    { cursor: "c".repeat(129) },
    { event: ["a"] },
  ]) {
    assert.equal(deliveriesRequest(query, types), null, JSON.stringify(query));
    assert.equal(
      (await h.call(R.deliveries, { adminUser: session([READ]), query })).status,
      400,
      JSON.stringify(query),
    );
  }
  assert.equal(h.fetched.length, 1);
});

test("the catalog is api/facts.json's, and a file without one is refused rather than read as no events", () => {
  const catalog = webhookCatalog();
  assert.ok(
    catalog.event_types.includes("transaction.confirmed") &&
      catalog.endpoint_limit === 50 &&
      catalog.max_attempts === 12,
  );
  const facts = { webhook_event_types: ["payout.failed"], webhook_endpoint_limit: 50, webhook_max_attempts: 12 };
  assert.deepEqual(catalogOf(JSON.stringify(facts)), {
    event_types: ["payout.failed"],
    endpoint_limit: 50,
    max_attempts: 12,
  });
  for (const broken of [
    { ...facts, webhook_event_types: [] },
    { ...facts, webhook_event_types: [""] },
    { ...facts, webhook_endpoint_limit: "50" },
    { webhook_endpoint_limit: 50, webhook_max_attempts: 12 },
    null,
  ]) {
    assert.throws(() => catalogOf(JSON.stringify(broken)), /names no webhook event types/, JSON.stringify(broken));
  }
});
