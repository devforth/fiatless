import assert from "node:assert/strict";
import test from "node:test";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { CONSOLE_API_BASE, type callFiatless, useBackend } from "./fiatless.js";
import { initBitcoinFlowApi } from "./bitcoinFlow.js";

const CANONICAL_ID = "10000000-0000-4000-8000-000000000001";
const WALLET_ID = "10000000-0000-4000-8000-000000000002";
const ASSET_ID = "10000000-0000-4000-8000-000000000003";
const BLOCKCHAIN_ID = "10000000-0000-4000-8000-000000000004";
const FAMILY_ID = "10000000-0000-4000-8000-000000000005";
const MOVEMENT_ID = `${WALLET_ID}:${ASSET_ID}:${CANONICAL_ID}`;
const TX_HASH = "a".repeat(64);
const EXPLORER = "https://mempool.space/signet/tx/{{tx_id}}";
const session = (permissions: string[]) => ({ permissions, dbUser: { role: "operator" } });
type Handler = (req: unknown, res: unknown) => Promise<void>;

function payload() {
  return {
    supported: true,
    status: "available",
    tx_hash: TX_HASH,
    network_id: BLOCKCHAIN_ID,
    source: "bitcoin-core",
    observed_at: "2026-09-17T12:00:00Z",
    inputs: [
      {
        index: 0,
        txid: "b".repeat(64),
        vout: 0,
        address: "input-private",
        value_sats: "9007199254740993",
        script_type: "witness_v1_taproot",
        script_hex: "input-script-private",
      },
    ],
    outputs: [
      {
        index: 0,
        address: "output-private",
        value_sats: "9007199254740900",
        script_type: "witness_v1_taproot",
        script_hex: "output-script-private",
      },
    ],
  };
}

function consoleWith(
  options: {
    mode?: AdminRuntimeMode;
    network?: string;
    family?: string;
    record?: Record<string, unknown> | null;
    chain?: Record<string, unknown> | null;
    payload?: unknown;
    response?: () => Response;
    lookupError?: Error;
    client?: typeof callFiatless;
  } = {},
) {
  const routes: Array<{ path: string; handler: Handler }> = [];
  const lookups: Array<{ resource: string; filters: unknown }> = [];
  const requests: Array<{ path: string; method: string; body: unknown }> = [];
  let authorized = 0;
  const app = {
    get(path: string, handler: Handler) {
      routes.push({ path, handler });
    },
  };
  const admin = {
    express: {
      authorize(handler: Handler) {
        authorized++;
        return handler;
      },
    },
    resource(resource: string) {
      return {
        async get(filters: unknown) {
          lookups.push({ resource, filters });
          if (options.lookupError) throw options.lookupError;
          if (resource === "wallet_transactions" || resource === "payments" || resource === "chain_transactions") {
            return options.record === undefined
              ? {
                  id: resource === "chain_transactions" ? CANONICAL_ID : MOVEMENT_ID,
                  chain_transaction_id: CANONICAL_ID,
                  blockchain_id: BLOCKCHAIN_ID,
                  tx_hash: TX_HASH,
                }
              : options.record;
          }
          if (resource === "blockchains") {
            return options.chain === undefined
              ? { id: BLOCKCHAIN_ID, chain_id: FAMILY_ID, network: options.network ?? "SIGNET", explorer_url: EXPLORER }
              : options.chain;
          }
          assert.equal(resource, "chains");
          return { id: FAMILY_ID, code: options.family ?? "bitcoin" };
        },
      };
    },
  };
  const client: typeof callFiatless =
    options.client ??
    (async (path, method, body) => {
      requests.push({ path, method, body });
      return {
        ok: true,
        response: options.response?.() ?? Response.json(options.payload === undefined ? payload() : options.payload),
      };
    });
  initBitcoinFlowApi(app as never, admin as never, options.mode ?? "testnet", client);
  async function call(resourceId = "wallet_transactions", recordId = MOVEMENT_ID, adminUser: unknown = session(["*"])) {
    const captured = { status: 200, body: undefined as any, headers: {} as Record<string, unknown> };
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
    };
    await routes[0].handler({ params: { resourceId, recordId }, adminUser }, res);
    return captured;
  }
  return { routes, lookups, requests, call, authorized };
}

test("the one read route is authorized and sits under the admin cookie prefix", async () => {
  const c = consoleWith();
  assert.equal(c.authorized, 1);
  assert.deepEqual(
    c.routes.map((route) => route.path),
    [`${CONSOLE_API_BASE}/transactions/:resourceId/:recordId/bitcoin-flow`],
  );
  const answer = await c.call();
  assert.equal(answer.headers["cache-control"], "no-store");
});

test("each resource requires its own show permission before any lookup or backend call", async () => {
  for (const resource of ["wallet_transactions", "payments", "chain_transactions"]) {
    for (const permissions of [
      [],
      [`${resource}:list`],
      [resource === "wallet_transactions" ? "chain_transactions:show" : "wallet_transactions:show"],
    ]) {
      const c = consoleWith();
      const answer = await c.call(
        resource,
        resource === "chain_transactions" ? CANONICAL_ID : MOVEMENT_ID,
        session(permissions),
      );
      assert.equal(answer.status, 403);
      assert.match(answer.body.error, new RegExp(`${resource}:show`));
      assert.deepEqual(c.lookups, []);
      assert.deepEqual(c.requests, []);
    }
  }
  const c = consoleWith();
  assert.equal((await c.call("wallet_transactions", MOVEMENT_ID, { dbUser: { role: "superadmin" } })).status, 403);
  assert.deepEqual(c.lookups, []);
});

test("resource whitelist and exact record-id shapes reject arbitrary lookups", async () => {
  for (const [resource, id] of [
    ["wallets", WALLET_ID],
    ["__proto__", CANONICAL_ID],
    ["chain_transactions", MOVEMENT_ID],
    ["chain_transactions", `${CANONICAL_ID}' OR TRUE`],
    ["wallet_transactions", CANONICAL_ID],
    ["wallet_transactions", `${MOVEMENT_ID}:extra`],
    ["wallet_transactions", `${WALLET_ID}:${ASSET_ID}:not-a-uuid`],
    ["payments", CANONICAL_ID],
    ["payments", `${MOVEMENT_ID}:extra`],
  ]) {
    const c = consoleWith();
    assert.equal((await c.call(resource, id)).status, 400);
    assert.deepEqual(c.lookups, []);
    assert.deepEqual(c.requests, []);
  }
});

test("a compound movement id resolves the canonical record in the database, not from browser text", async () => {
  const otherCanonical = "10000000-0000-4000-8000-000000000009";
  const c = consoleWith({
    record: {
      id: MOVEMENT_ID,
      chain_transaction_id: { pk: otherCanonical },
      blockchain_id: { pk: BLOCKCHAIN_ID },
      tx_hash: TX_HASH,
    },
  });
  const answer = await c.call();
  assert.equal(answer.status, 200);
  assert.deepEqual(c.lookups[0], {
    resource: "wallet_transactions",
    filters: [{ field: "id", operator: "eq", value: MOVEMENT_ID }],
  });
  assert.deepEqual(c.requests, [
    { path: `/api/v1/transactions/${otherCanonical}/bitcoin-flow`, method: "GET", body: undefined },
  ]);
  assert.equal(answer.body.network, "SIGNET");
  assert.equal(answer.body.explorer_url, EXPLORER);
  assert.equal(answer.body.inputs[0].value_sats, "9007199254740993");
});

test("canonical records use their own grant and retain null previous-output evidence", async () => {
  const body = { ...payload(), inputs: [{ index: 0, txid: "b".repeat(64), vout: 0, value_sats: null }] };
  const c = consoleWith({ payload: body });
  const answer = await c.call(
    "chain_transactions",
    CANONICAL_ID,
    session(["chain_transactions:show", "field:chain_transactions.sender_address"]),
  );
  assert.equal(answer.status, 200);
  assert.equal(answer.body.inputs[0].value_sats, null);
  assert.equal(answer.body.inputs_visible, true);
  assert.equal(answer.body.outputs_visible, false);
  assert.deepEqual(answer.body.outputs, []);
  assert.equal(c.lookups[0].resource, "chain_transactions");
});

test("deployment mode fences both resources before any backend request", async () => {
  for (const resource of ["wallet_transactions", "payments", "chain_transactions"]) {
    for (const [mode, network] of [
      ["testnet", "MAINNET"],
      ["mainnet", "SIGNET"],
    ] as const) {
      const c = consoleWith({ mode, network });
      const answer = await c.call(resource, resource === "chain_transactions" ? CANONICAL_ID : MOVEMENT_ID);
      assert.equal(answer.status, 404);
      assert.deepEqual(c.requests, []);
    }
  }
  const c = consoleWith({ mode: "invalid" as AdminRuntimeMode });
  assert.equal((await c.call()).status, 503);
  assert.deepEqual(c.lookups, []);
});

test("a mainnet Bitcoin record reads its flow as a testnet one does; another family says so without a backend call", async () => {
  const mainnet = consoleWith({ mode: "mainnet", network: "MAINNET" });
  const mainnetAnswer = await mainnet.call();
  assert.equal(mainnetAnswer.status, 200);
  assert.equal(mainnetAnswer.body.supported, true);
  assert.equal(mainnetAnswer.body.status, "available");
  assert.equal(mainnetAnswer.body.network, "MAINNET");
  assert.deepEqual(mainnet.requests, [
    { path: `/api/v1/transactions/${CANONICAL_ID}/bitcoin-flow`, method: "GET", body: undefined },
  ]);
  const other = consoleWith({ family: "ethereum" });
  const otherAnswer = await other.call();
  assert.deepEqual(
    [otherAnswer.body.supported, otherAnswer.body.status, otherAnswer.body.retryable],
    [false, "unavailable", false],
  );
  assert.deepEqual(other.requests, []);
});

test("field grants expose only their own side and no future payload properties", async () => {
  for (const [inputsVisible, outputsVisible] of [
    [false, false],
    [true, false],
    [false, true],
    [true, true],
  ]) {
    const raw = {
      ...payload(),
      internal_secret: "envelope-private",
      input_total: "input-total-private",
      output_total: "output-total-private",
    };
    Object.assign(raw.inputs[0], { future_secret: "future-private", nested: { address: "nested-private" } });
    Object.assign(raw.outputs[0], { future_secret: "future-private", nested: { address: "nested-private" } });
    const grants = [
      "wallet_transactions:show",
      "field:chain_transactions.sender_address",
      "field:chain_transactions.recipient_address",
    ];
    if (inputsVisible) grants.push("field:wallet_transactions.sender_address");
    if (outputsVisible) grants.push("field:wallet_transactions.recipient_address");
    const c = consoleWith({ payload: raw });
    const answer = await c.call("wallet_transactions", MOVEMENT_ID, session(grants));
    assert.equal(answer.status, 200);
    assert.equal(answer.body.inputs_visible, inputsVisible);
    assert.equal(answer.body.outputs_visible, outputsVisible);
    assert.equal(answer.body.inputs.length, inputsVisible ? 1 : 0);
    assert.equal(answer.body.outputs.length, outputsVisible ? 1 : 0);
    const encoded = JSON.stringify(answer.body);
    for (const marker of [
      "envelope-private",
      "future-private",
      "nested-private",
      "input-total-private",
      "output-total-private",
    ])
      assert.ok(!encoded.includes(marker));
    if (!inputsVisible)
      for (const marker of ["input-private", "input-script-private", "9007199254740993", "b".repeat(64)])
        assert.ok(!encoded.includes(marker));
    if (!outputsVisible)
      for (const marker of ["output-private", "output-script-private", "9007199254740900"])
        assert.ok(!encoded.includes(marker));
  }
});

test("a payment reads its own record and reveals each side only by its own payments field grant", async () => {
  const movementGrants = ["field:wallet_transactions.sender_address", "field:wallet_transactions.recipient_address"];
  for (const [inputsVisible, outputsVisible] of [
    [false, false],
    [true, false],
    [false, true],
    [true, true],
  ]) {
    const grants = ["payments:show", ...movementGrants];
    if (inputsVisible) grants.push("field:payments.sender_address");
    if (outputsVisible) grants.push("field:payments.deposit_address");
    const c = consoleWith();
    const answer = await c.call("payments", MOVEMENT_ID, session(grants));
    assert.equal(answer.status, 200);
    assert.deepEqual(c.lookups[0], {
      resource: "payments",
      filters: [{ field: "id", operator: "eq", value: MOVEMENT_ID }],
    });
    assert.deepEqual(
      c.requests.map((request) => request.path),
      [`/api/v1/transactions/${CANONICAL_ID}/bitcoin-flow`],
    );
    assert.equal(answer.body.inputs_visible, inputsVisible);
    assert.equal(answer.body.outputs_visible, outputsVisible);
    const encoded = JSON.stringify(answer.body);
    assert.equal(encoded.includes("input-private"), inputsVisible);
    assert.equal(encoded.includes("output-private"), outputsVisible);
  }
});

test("upstream identity mismatches fail closed without disclosing any transaction side", async () => {
  for (const mismatch of [{ tx_hash: "c".repeat(64) }, { network_id: FAMILY_ID }]) {
    const c = consoleWith({ payload: { ...payload(), ...mismatch } });
    const answer = await c.call();
    assert.equal(answer.status, 502);
    assert.match(answer.body.error, /inconsistent/);
    assert.ok(!JSON.stringify(answer.body).includes("private"));
  }
});

test("a txid spelled other than Core spells it is no Bitcoin txid", async () => {
  for (const tx_hash of [`0x${TX_HASH}`, TX_HASH.toUpperCase()]) {
    const c = consoleWith({
      record: { id: MOVEMENT_ID, chain_transaction_id: CANONICAL_ID, blockchain_id: BLOCKCHAIN_ID, tx_hash },
    });
    const answer = await c.call();
    assert.equal(answer.status, 503, tx_hash);
    assert.deepEqual(c.requests, []);
  }
});

test("malformed backend data and HTTP errors never pass through raw bodies", async () => {
  for (const c of [
    consoleWith({ payload: { ...payload(), inputs: null } }),
    consoleWith({ payload: { ...payload(), inputs: [] } }),
    consoleWith({ payload: { ...payload(), outputs: [] } }),
    consoleWith({ payload: { ...payload(), supported: false } }),
    consoleWith({ payload: { ...payload(), outputs: [{ index: 0, value_sats: 12.5 }] } }),
    consoleWith({ payload: { ...payload(), source: "https://private-node" } }),
    consoleWith({ response: () => new Response("private node credentials", { status: 503 }) }),
    consoleWith({ response: () => new Response("private non-json body", { status: 200 }) }),
  ]) {
    const answer = await c.call();
    assert.ok(answer.status >= 500);
    assert.ok(!JSON.stringify(answer.body).includes("private"));
  }
});

test("missing records, chain lookups and database failures never reach the backend", async () => {
  const missing = consoleWith({ record: null });
  assert.equal((await missing.call()).status, 404);
  assert.deepEqual(missing.requests, []);
  const noChain = consoleWith({ chain: null });
  assert.equal((await noChain.call()).status, 404);
  assert.deepEqual(noChain.requests, []);
  const broken = consoleWith({ lookupError: new Error("private database connection") });
  assert.equal((await broken.call()).status, 503);
  assert.deepEqual(broken.requests, []);
});

test("unavailable node evidence preserves an explicit state and an unsafe explorer template is omitted", async () => {
  const c = consoleWith({
    payload: {
      ...payload(),
      status: "unavailable",
      reason: "This transaction has no current indexed inclusion block.",
      inputs: [],
      outputs: [],
    },
    chain: { id: BLOCKCHAIN_ID, chain_id: FAMILY_ID, network: "SIGNET", explorer_url: "javascript:alert('{{tx_id}}')" },
  });
  const answer = await c.call();
  assert.equal(answer.status, 200);
  assert.equal(answer.body.status, "unavailable");
  assert.match(answer.body.reason, /inclusion block/);
  assert.equal(answer.body.explorer_url, undefined);
});

test("the default internal client uses the service credential and a fixed GET path", async () => {
  const previousFetch = globalThis.fetch;
  const requests: Array<{ path: string; options: RequestInit | undefined }> = [];
  useBackend({ url: "http://localhost:8080", key: "test-console-service-key" });
  globalThis.fetch = (async (url: string | URL | Request, options?: RequestInit) => {
    requests.push({ path: String(url), options });
    return Response.json(payload());
  }) as typeof fetch;
  try {
    const { callFiatless } = await import("./fiatless.js");
    const c = consoleWith({ client: callFiatless });
    assert.equal((await c.call()).status, 200);
    assert.equal(requests.length, 1);
    assert.ok(requests[0].path.endsWith(`/api/v1/transactions/${CANONICAL_ID}/bitcoin-flow`));
    assert.equal(requests[0].options?.method, "GET");
    assert.equal(requests[0].options?.body, undefined);
    assert.equal(new Headers(requests[0].options?.headers).get("Authorization"), "Bearer test-console-service-key");
  } finally {
    globalThis.fetch = previousFetch;
    useBackend(null);
  }
});
