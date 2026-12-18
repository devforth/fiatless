import test from "node:test";
import assert from "node:assert/strict";
import { EventEmitter } from "node:events";

import { ANONYMOUS_SOCKETS, initLiveUpdates, liveTopicAuth } from "./live.js";
import {
  LIVE_TOPICS,
  TOPIC_DEBOUNCE_MS,
  TOPIC_KEYS,
  liveTopicOf,
  liveTopicPath,
  type LiveTopic,
} from "../../custom/shared/liveTopics.js";
import { WILDCARD, type RoleStore } from "../permissions.js";
import { seedRoleGrants } from "../seedRoles.js";
import { SESSION_COLLECTION } from "../sessionStore.js";

class FakeClient extends EventEmitter {
  readonly queries: string[] = [];
  readonly released: unknown[] = [];
  listenError: Error | undefined;
  diesOnListen: Error | undefined;

  async query(sql: string): Promise<unknown> {
    this.queries.push(sql);
    if (this.listenError) throw this.listenError;
    // A FATAL in the same read as the reply: pg emits the error before the await resumes.
    if (this.diesOnListen) this.emit("error", this.diesOnListen);
    return { rows: [] };
  }

  release(destroy: unknown): void {
    this.released.push(destroy);
  }

  notify(payload?: string): void {
    this.emit("notification", { channel: "console_changes", payload });
  }
}

type Step = { connect: Error } | { listen: Error } | { dies: Error };

// Each connect plays the next step of the script; past its end every connect gets a healthy client.
function harness(script: Step[] = []) {
  const clients: FakeClient[] = [];
  const published: [string, unknown][] = [];
  const filters: [string, ((viewer: unknown) => Promise<boolean>) | undefined][] = [];
  const lines: string[] = [];
  const state = { connects: 0, publishError: null as Error | null };
  const pool = {
    connect: async () => {
      state.connects += 1;
      const step = script.shift();
      if (step && "connect" in step) throw step.connect;
      const client = new FakeClient();
      if (step && "listen" in step) client.listenError = step.listen;
      if (step && "dies" in step) client.diesOnListen = step.dies;
      clients.push(client);
      return client;
    },
  };
  const admin = {
    resource: () => ({ dataConnector: { client: pool } }),
    websocket: {
      publish: (topic: string, data: unknown, filter?: (viewer: unknown) => Promise<boolean>) => {
        if (state.publishError) throw state.publishError;
        published.push([topic, data]);
        filters.push([topic, filter]);
      },
    },
  };
  const sink = (line: string) => void lines.push(line);
  const relay = initLiveUpdates(admin as never, { info: sink, error: sink });
  return { clients, published, filters, lines, state, relay };
}

const settle = () => new Promise<void>((resolve) => setImmediate(resolve));
const table = (name: string) => JSON.stringify({ t: name });
const everyTopic = () => LIVE_TOPICS.map((topic) => [liveTopicPath(topic), {}]);
const LISTENING = "Live updates: listening on console_changes";

test("changes inside a topic's window publish it once and empty; each topic keeps its own window", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness();
  await settle();
  live.published.length = 0;
  assert.ok(TOPIC_DEBOUNCE_MS.payouts < TOPIC_DEBOUNCE_MS.balances);

  // withdrawals moves payouts and balances; the reservation moves balances again inside its window.
  live.clients[0].notify(table("withdrawals"));
  live.clients[0].notify(table("withdrawal_reservations"));
  live.clients[0].notify(table("withdrawals"));
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.payouts - 1);
  assert.deepEqual(live.published, []);
  t.mock.timers.tick(1);
  assert.deepEqual(live.published, [["/live/payouts", {}]]);
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.balances - TOPIC_DEBOUNCE_MS.payouts);
  assert.deepEqual(live.published, [
    ["/live/payouts", {}],
    ["/live/balances", {}],
  ]);
  t.mock.timers.tick(60_000);
  assert.equal(live.published.length, 2);
});

test("a change just before a window closes never pushes it back", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness();
  await settle();
  live.published.length = 0;
  const window = TOPIC_DEBOUNCE_MS.sync;

  live.clients[0].notify(table("chain_sync_checkpoints"));
  t.mock.timers.tick(window - 1);
  live.clients[0].notify(table("chain_sync_checkpoints"));
  assert.deepEqual(live.published, []);
  t.mock.timers.tick(1);
  assert.deepEqual(live.published, [["/live/sync", {}]]);
  t.mock.timers.tick(3 * window);
  assert.deepEqual(live.published, [["/live/sync", {}]]);
});

test("an unknown table or a malformed payload publishes nothing", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness();
  await settle();
  live.published.length = 0;

  for (const payload of [
    undefined,
    "",
    "not json",
    "null",
    "7",
    "[]",
    '"withdrawals"',
    '{"t":7}',
    '{"table":"withdrawals"}',
    table("admin_users"),
    table("constructor"),
  ]) {
    live.clients[0].notify(payload);
  }
  t.mock.timers.tick(60_000);
  assert.deepEqual(live.published, []);

  // Still listening: the next known table publishes.
  live.clients[0].notify(table("audit_events"));
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.audit);
  assert.deepEqual(live.published, [["/live/audit", {}]]);
});

test("a lost connection is destroyed, LISTENs again a second later, and every topic republishes", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness();
  await settle();
  assert.deepEqual(live.clients[0].queries, ["LISTEN console_changes"]);
  assert.deepEqual(live.published, everyTopic());
  assert.deepEqual(live.lines, [LISTENING]);
  live.published.length = 0;

  live.clients[0].emit("error", new Error("Connection terminated unexpectedly"));
  live.clients[0].emit("end");
  assert.deepEqual(live.clients[0].released, [true]);
  t.mock.timers.tick(999);
  await settle();
  assert.equal(live.clients.length, 1);
  t.mock.timers.tick(1);
  await settle();
  assert.equal(live.clients.length, 2);
  assert.deepEqual(live.clients[1].queries, ["LISTEN console_changes"]);
  assert.deepEqual(live.published, everyTopic());
  assert.deepEqual(live.lines, [
    LISTENING,
    "Live updates: Connection terminated unexpectedly; reconnecting in 1 s",
    LISTENING,
  ]);

  live.published.length = 0;
  live.clients[1].notify(table("audit_events"));
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.audit);
  assert.deepEqual(live.published, [["/live/audit", {}]]);
});

test("failed attempts back off from 1 s doubling to a 30 s cap, and a LISTEN resets it", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const refused: Step = { connect: new Error("connect ECONNREFUSED 127.0.0.1:5432") };
  const live = harness([{ listen: new Error("permission denied") }, ...Array(6).fill(refused)]);
  await settle();
  assert.deepEqual(live.clients[0].released, [true], "a connection whose LISTEN failed went back to the pool");

  for (const delay of [1000, 2000, 4000, 8000, 16000, 30000, 30000]) {
    const before = live.state.connects;
    t.mock.timers.tick(delay - 1);
    await settle();
    assert.equal(live.state.connects, before, `retried before ${delay} ms`);
    t.mock.timers.tick(1);
    await settle();
    assert.equal(live.state.connects, before + 1, `did not retry at ${delay} ms`);
  }

  live.clients[1].emit("end");
  t.mock.timers.tick(1000);
  await settle();
  const refusedLine = (seconds: number) =>
    `Live updates: connect ECONNREFUSED 127.0.0.1:5432; reconnecting in ${seconds} s`;
  assert.deepEqual(live.lines, [
    "Live updates: permission denied; reconnecting in 1 s",
    ...[2, 4, 8, 16, 30, 30].map(refusedLine),
    LISTENING,
    "Live updates: connection ended; reconnecting in 1 s",
    LISTENING,
  ]);
});

test("a connection that dies as its LISTEN completes is never announced as listening", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness([{ dies: new Error("terminating connection due to administrator command") }]);
  await settle();
  assert.deepEqual(live.clients[0].released, [true]);
  assert.deepEqual(live.published, []);
  assert.deepEqual(live.lines, [
    "Live updates: terminating connection due to administrator command; reconnecting in 1 s",
  ]);

  t.mock.timers.tick(1000);
  await settle();
  assert.deepEqual(live.published, everyTopic());
  assert.equal(live.lines.at(-1), LISTENING);
});

test("every signal asks each socket again: it reaches only a viewer whose grants, as last re-authorized, hold the topic's key", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness();
  await settle();
  assert.deepEqual(
    live.filters.map(([topic]) => topic),
    LIVE_TOPICS.map(liveTopicPath),
  );
  live.clients[0].notify(table("audit_events"));
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.audit);
  // The user AdminForth's socket broker refreshes every 10 s, with the console's grants resolved onto it.
  const socket = (permissions?: unknown) => ({ pk: "u1", dbUser: { id: "u1", role: "r" }, permissions });
  for (const [topic, filter] of live.filters) {
    assert.ok(filter, `${topic} goes to every subscriber, whatever its role now`);
    const keys = TOPIC_KEYS[liveTopicOf(topic)!];
    for (const key of keys) assert.equal(await filter(socket([key])), true, `${topic} and ${key}`);
    assert.equal(await filter(socket([WILDCARD])), true, topic);
    for (const refused of [socket(["wallets:show"]), socket([]), socket(), null]) {
      assert.equal(await filter(refused), false, `${topic} reached ${JSON.stringify(refused)}`);
    }
  }
});

test("a publish that throws is logged and never escapes the listener", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness();
  await settle();
  live.published.length = 0;

  live.state.publishError = new Error("socket closed");
  live.clients[0].notify(table("audit_events"));
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.audit);
  await settle();
  assert.deepEqual(live.lines, [LISTENING, "Live updates: publishing audit failed: socket closed"]);

  live.state.publishError = null;
  live.clients[0].notify(table("audit_events"));
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.audit);
  assert.deepEqual(live.published, [["/live/audit", {}]]);
});

const viewer = (role: unknown) => ({ pk: "u1", sessionId: "s1", dbUser: { id: "u1", email: "ops@example.com", role } });

// Read at call time, so a test can revoke a grant between two subscriptions.
function roles(grants: Record<string, unknown>): () => RoleStore {
  return () => ({
    get: async (name: string) => (Object.hasOwn(grants, name) ? { permissions: grants[name] } : null),
  });
}

// Stored sessions, keyed as the sessions plugin keys them; by default the viewer's own.
function sessions(stored: string[] = [`${SESSION_COLLECTION}:u1:s1`], reads: string[] = []) {
  return {
    get: async (key: string, collection?: string) => {
      reads.push(`${collection}:${key}`);
      return stored.includes(`${collection}:${key}`) ? "{}" : null;
    },
  };
}

// The account as the database holds it at subscription time: enrolled, in the role it holds now.
const enrolled = (role?: unknown) => async (pk: string) => ({ id: pk, twofa_secret: "ENROLLED", role });

async function admittedTopics(auth: ReturnType<typeof liveTopicAuth>, who: unknown): Promise<LiveTopic[]> {
  const admitted: LiveTopic[] = [];
  for (const topic of LIVE_TOPICS) {
    if (await auth(liveTopicPath(topic), who)) admitted.push(topic);
  }
  return admitted;
}

test("the seeded merchant follows payouts and its other money topics, never sweeps or audit", async () => {
  const { CONSOLE_CATALOG_INPUT } = await import("../index.js");
  const merchant = seedRoleGrants(CONSOLE_CATALOG_INPUT).find((role) => role.name === "merchant");
  assert.ok(merchant);
  const auth = liveTopicAuth(roles({ merchant: merchant.permissions }), sessions(), enrolled("merchant"));
  assert.deepEqual(await admittedTopics(auth, viewer("merchant")), [
    "transactions",
    "payouts",
    "customers",
    "sync",
    "balances",
    "cases",
    "prices",
  ]);
});

test("the wildcard opens every live topic; no session, no role, or a role without grants opens none", async () => {
  const grants = roles({ security_admin: [WILDCARD], emptied: [] });
  const auth = liveTopicAuth(grants, sessions(), enrolled("security_admin"));
  assert.deepEqual(await admittedTopics(auth, viewer("security_admin")), [...LIVE_TOPICS]);
  for (const who of [null, undefined, {}, { dbUser: {} }]) {
    assert.deepEqual(await admittedTopics(auth, who), [], JSON.stringify(who));
  }
  for (const role of ["deleted_role", "emptied", 7, undefined]) {
    assert.deepEqual(
      await admittedTopics(liveTopicAuth(grants, sessions(), enrolled(role)), viewer(role)),
      [],
      JSON.stringify(role),
    );
  }
});

test("a revoked grant refuses the next subscription", async () => {
  const grants: Record<string, string[]> = { merchant: ["withdrawals:list"] };
  const auth = liveTopicAuth(roles(grants), sessions(), enrolled("merchant"));
  assert.equal(await auth("/live/payouts", viewer("merchant")), true);
  grants.merchant = [];
  assert.equal(await auth("/live/payouts", viewer("merchant")), false);
});

test("a revoked session subscribes to nothing, a show page included; a live one keeps its topics", async () => {
  const stored = [`${SESSION_COLLECTION}:u1:live`];
  const auth = liveTopicAuth(roles({ security_admin: [WILDCARD] }), sessions(stored), enrolled("security_admin"));
  const signedIn = (sessionId: string) => ({ ...viewer("security_admin"), sessionId });
  assert.deepEqual(await admittedTopics(auth, signedIn("live")), [...LIVE_TOPICS]);
  assert.equal(await auth("/showPage/withdrawals/1", signedIn("live")), true);
  assert.deepEqual(await admittedTopics(auth, signedIn("revoked")), []);
  assert.equal(await auth("/showPage/withdrawals/1", signedIn("revoked")), false);
});

test("a token with no session id subscribes to nothing, a show page included, whatever its grants", async () => {
  const reads: string[] = [];
  const auth = liveTopicAuth(
    roles({ security_admin: [WILDCARD] }),
    sessions(undefined, reads),
    enrolled("security_admin"),
  );
  // From before the sessions plugin, or minted with the secret: no session to revoke, so none to admit.
  for (const sessionId of [undefined, null, ""]) {
    const sessionless = { ...viewer("security_admin"), sessionId };
    assert.deepEqual(await admittedTopics(auth, sessionless), [], JSON.stringify(sessionId));
    assert.equal(await auth("/showPage/withdrawals/1", sessionless), false, JSON.stringify(sessionId));
  }
  assert.deepEqual(reads, []);
  assert.deepEqual(await admittedTopics(auth, viewer("security_admin")), [...LIVE_TOPICS]);
  assert.equal(reads.at(-1), `${SESSION_COLLECTION}:u1:s1`);
});

test("an account with no factor on record subscribes to nothing, as the database says now, not as the socket connected", async () => {
  const factor: Record<string, string | null> = { u1: "ENROLLED" };
  const auth = liveTopicAuth(roles({ security_admin: [WILDCARD] }), sessions(), async (pk) =>
    Object.hasOwn(factor, pk) ? { id: pk, twofa_secret: factor[pk], role: "security_admin" } : null,
  );
  // The session is live, so only the factor rule stands here.
  const socket = {
    ...viewer("security_admin"),
    dbUser: { ...viewer("security_admin").dbUser, twofa_secret: "ENROLLED" },
  };
  assert.deepEqual(await admittedTopics(auth, socket), [...LIVE_TOPICS]);
  assert.equal(await auth("/showPage/withdrawals/1", socket), true);

  factor.u1 = null;
  assert.deepEqual(await admittedTopics(auth, socket), [], "a reset account's open socket still subscribes");
  assert.equal(await auth("/showPage/withdrawals/1", socket), false);
  delete factor.u1;
  assert.equal(await auth("/showPage/withdrawals/1", socket), false, "a deleted account's socket subscribes");
});

test("a socket subscribes as the role its account holds now, not the one it connected with", async () => {
  const grants = roles({ operator: ["audit_events:list"], merchant: ["withdrawals:list"] });
  const demoted = liveTopicAuth(grants, sessions(), enrolled("merchant"));
  assert.equal(
    await demoted("/live/audit", viewer("operator")),
    false,
    "a demoted account's socket still follows the audit log",
  );
  assert.equal(await demoted("/live/payouts", viewer("operator")), true);
  const promoted = liveTopicAuth(grants, sessions(), enrolled("operator"));
  assert.equal(await promoted("/live/audit", viewer("merchant")), true);
});

test("an unknown live topic or any other topic is refused before a role is read", async () => {
  let lookups = 0;
  const auth = liveTopicAuth(
    () => ({
      get: async () => {
        lookups += 1;
        return { permissions: [WILDCARD] };
      },
    }),
    sessions(),
    enrolled("security_admin"),
  );
  for (const topic of [
    "/live/secrets",
    "/live/",
    "/live/payouts/1",
    "/live/PAYOUTS",
    "/payouts",
    "payouts",
    "/showpage/withdrawals/1",
    "/api/live/payouts",
    "",
  ]) {
    assert.equal(await auth(topic, viewer("security_admin")), false, topic);
  }
  assert.equal(lookups, 0);
});

test("AdminForth's show-page topic stays open to a signed-in viewer and closed to an anonymous socket", async () => {
  const auth = liveTopicAuth(roles({}), sessions(), enrolled("merchant"));
  assert.equal(await auth("/showPage/withdrawals/0192f6c1-7c1e-7d2a-9d8e-3f1b2c4d5e6f", viewer("merchant")), true);
  assert.equal(await auth("/showPage/withdrawals/0192f6c1-7c1e-7d2a-9d8e-3f1b2c4d5e6f", null), false);
});

test("the console installs this topic auth, not AdminForth's default that admits any signed-in viewer", async (t) => {
  const { admin } = await import("../index.js");
  const { getUserByPk, resource } = admin;
  admin.getUserByPk = enrolled("security_admin") as typeof admin.getUserByPk;
  // The console's session store reads through this pool: every session is stored.
  admin.resource = (() => ({
    dataConnector: { client: { query: async () => ({ rows: [{ value: "{}" }] }) } },
  })) as never;
  t.after(() => {
    admin.getUserByPk = getUserByPk;
    admin.resource = resource;
  });
  const auth = admin.config.auth?.websocketTopicAuth;
  assert.ok(auth);
  assert.equal(await auth("/live/secrets", viewer("security_admin") as never), false);
  assert.equal(await auth("/showPage/withdrawals/1", viewer("security_admin") as never), true);
});

// A socket as AdminForth's server hands it to the broker; close() runs its close handlers, as ws does.
function socket(adminUser: unknown) {
  const closes: (() => void)[] = [];
  const sent: string[] = [];
  const client = {
    id: Math.random().toString(36),
    adminUser,
    lastPing: Date.now(),
    topics: new Set<string>(),
    authorize: async () => ({ status: "ok", adminUser }),
    send: (message: string) => void sent.push(message),
    onMessage: () => {},
    onClose: (handler: () => void) => void closes.push(handler),
    closed: false,
    close() {
      client.closed = true;
      for (const handler of closes) handler();
    },
  };
  return { client, sent };
}

test("the console's broker keeps at most ANONYMOUS_SOCKETS sockets without a session, and never caps a signed-in one", async (t) => {
  const { admin } = await import("../index.js");
  // AdminForth's dead-socket checker loops forever once a socket registers.
  t.mock.method(admin.websocket as unknown as { startChecker(): Promise<void> }, "startChecker", async () => {});
  const anonymous = Array.from({ length: ANONYMOUS_SOCKETS }, () => socket(null));
  for (const { client } of anonymous) admin.websocket.registerWsClient(client as never);
  assert.ok(anonymous.every(({ client, sent }) => !client.closed && sent.includes('{"type":"ready"}')));

  const over = socket(null);
  admin.websocket.registerWsClient(over.client as never);
  assert.deepEqual([over.client.closed, over.sent], [true, []], "a socket past the cap was registered");
  const viewer = socket({ pk: "a", dbUser: { id: "a" } });
  admin.websocket.registerWsClient(viewer.client as never);
  assert.deepEqual([viewer.client.closed, viewer.sent], [false, ['{"type":"ready"}']]);

  anonymous[0].client.close();
  const next = socket(null);
  admin.websocket.registerWsClient(next.client as never);
  assert.deepEqual([next.client.closed, next.sent], [false, ['{"type":"ready"}']], "a closed socket kept its place");
});

test("a viewer that (re)subscribes gets one catch-up signal for that topic, and nobody else does", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const live = harness();
  await settle();
  live.published.length = 0;
  live.filters.length = 0;

  live.relay.resync(liveTopicPath("payouts"), { dbUser: { id: "u-1" } });
  live.relay.resync("/live/secrets", { dbUser: { id: "u-1" } });
  live.relay.resync(liveTopicPath("audit"), {});
  t.mock.timers.tick(TOPIC_DEBOUNCE_MS.payouts - 1);
  assert.deepEqual(live.published, []);
  t.mock.timers.tick(1);
  await settle();
  assert.deepEqual(live.published, [[liveTopicPath("payouts"), {}]]);
  const filter = live.filters[0][1];
  assert.ok(filter);
  assert.equal(await filter({ dbUser: { id: "u-1" } }), true);
  assert.equal(await filter({ dbUser: { id: "u-2" } }), false);
  assert.equal(await filter({}), false);
});
