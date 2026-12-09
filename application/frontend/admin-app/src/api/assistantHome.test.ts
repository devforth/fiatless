import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import express from "express";
import { connectMcp } from "@adminforth/agent/dist/tools/mcpConnection.js";

import {
  ASSISTANT_KEY,
  ASSISTANT_TOOLS,
  READ_ACTION,
  assistantGate,
  pruneAssistantTools,
  toolNameOf,
} from "../assistant.js";
import { PAYOUT_FAILURE_CODES, PAYOUT_WAITING_CODES } from "../../custom/shared/withdrawalState.js";
import { DOORS, WILDCARD, catalogKeys, doorKey } from "../permissions.js";
import { HOME_TOOL_PATH } from "./assistantHome.js";
import { ARRIVING_SQL, ATTENTION_SQL, TREASURY_SQL } from "./overview.js";
import { OPEN_INCIDENTS_SQL } from "./treasuryIncidents.js";
import { useBackend } from "./fiatless.js";

const TOOL = "assistant_home_overview";
const BALANCES = "custom:balances.read";
const SESSION = "5d0c8a8e-2b7a-4c1e-9d3f-0a1b2c3d4e5f";
const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const TRX = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";
const USDT = "7e1e3d8c-5f22-4a3f-8b2d-3a2e0a499c6b";
const EXTRA = "8f2f4e9d-6a33-4b4a-9c3e-4b3f1b5aad7c";
const PAYOUT = "9a3a5fae-7b44-4c5b-8d4f-5c4a2c6bbe8d";
const INCIDENT = "0b4b6a0f-8c55-4d6c-9e5a-6d5b3d7ccf9e";
const EXACT = "12345678901234567890.123456789012345678";
const FAILED_AT = new Date(Date.now() - 121 * 60_000);
const DETECTED_AT = new Date("2026-09-26T08:00:00Z");
const REFUSED_AT = "2026-10-13T09:30:00.000Z";

// Planted in fields the tool must not pass on.
const TREASURY_ADDRESS = "TSecretTreasuryAddress000000000000";
const DEPOSIT_ADDRESS = "TSecretDepositAddress0000000000000";
const DESTINATION = "TSecretDestinationAddress000000000";
const COUNTED_BY = "counter@example.com";
const INCIDENT_HASH = "0xincidentfeed";

type Row = Record<string, unknown>;

const custody = (amount: string, extra: Row = {}) => ({
  amount,
  treasury: amount,
  deposits: "0",
  deposits_complete: true,
  staked: null,
  position: 120,
  block_hash: "0xblock",
  read_at: "2026-09-26T09:00:00Z",
  source: "solidity",
  address: TREASURY_ADDRESS,
  ...extra,
});
const funding = {
  automatic: true,
  reason: null,
  counted_since: null,
  last_count: { position: 100, at: "2026-09-25T09:00:00Z", by: COUNTED_BY, amount: "5" },
};

const NETWORKS = [
  {
    network_id: NETWORK,
    name: "Tron",
    namespace: "tron",
    main_address: TREASURY_ADDRESS,
    assets: [
      {
        asset_id: TRX,
        symbol: "TRX",
        decimals: 6,
        custody: custody(EXACT, { treasury: "2061.889039", deposits: "5", deposits_complete: false, staked: "4000" }),
        counted: "2000",
        gap: "61.889039",
        gap_state: "countable",
        not_settled_reason: null,
        ledger: { confirmed: "2000", held: "12.5", available: "1987.5", address: DEPOSIT_ADDRESS },
        payable: "1987.5",
        funding,
      },
      {
        asset_id: USDT,
        symbol: "USDT",
        decimals: 6,
        custody: custody("10"),
        counted: null,
        gap: null,
        gap_state: "not_settled",
        not_settled_reason: "movement_unconfirmed",
        ledger: { confirmed: "0", held: "0", available: "0" },
        payable: "0",
        transfer_refusal: { code: "token_refuses_the_treasury", since: REFUSED_AT },
        funding,
      },
    ],
  },
];

// Home's attention rows carry the lanes' last error, which can quote a node's URL or an address.
const NODE_ERROR = "rpc https://node.internal:8545 refused TSecretLastErrorAddress0000000";
const payout = (): Row => ({
  id: PAYOUT,
  blockchain_id: NETWORK,
  chain_asset_id: USDT,
  status: "failed",
  failure_code: "node_rejected",
  tx_hash: "0xfeed",
  amount: "25.5",
  waiting_since: FAILED_AT,
  chain_name: "Tron",
  network: "NILE",
  destination_address: DESTINATION,
  last_error: NODE_ERROR,
});

function homeRows(sql: string): Row[] {
  if (sql === TREASURY_SQL) {
    return [
      {
        blockchain_id: NETWORK,
        chain_name: "Tron",
        network: "NILE",
        chain_asset_id: TRX,
        coin_code: "trx",
        address: TREASURY_ADDRESS,
      },
    ];
  }
  if (sql === ARRIVING_SQL) {
    return [
      {
        blockchain_id: NETWORK,
        chain_asset_id: TRX,
        symbol: "TRX",
        amount: "7.000001",
        sender_address: DEPOSIT_ADDRESS,
      },
      { blockchain_id: NETWORK, chain_asset_id: EXTRA, symbol: "EXTRA", amount: "3" },
    ];
  }
  if (sql === ATTENTION_SQL) return [payout()];
  if (sql === OPEN_INCIDENTS_SQL) {
    return [
      {
        id: INCIDENT,
        blockchain_id: NETWORK,
        chain_name: "Tron",
        network: "NILE",
        wallet_id: EXTRA,
        chain_asset_id: TRX,
        chain_transaction_id: PAYOUT,
        tx_hash: INCIDENT_HASH,
        symbol: "TRX",
        amount: "-12.000000000000000001",
        kind: "outside_outflow",
        detected_at: DETECTED_AT,
      },
    ];
  }
  throw new Error(`unexpected query: ${sql}`);
}

let rowsFor: (sql: string) => Row[] = homeRows;
let backend: () => Promise<Response> = async () => Response.json({ networks: NETWORKS });
const queried: string[] = [];
const queryParams = new Map<string, unknown>();
const fetched: { url: string; method?: string }[] = [];
const audited: Row[] = [];

function reset() {
  rowsFor = homeRows;
  backend = async () => Response.json({ networks: NETWORKS });
  queried.length = 0;
  queryParams.clear();
  fetched.length = 0;
  audited.length = 0;
}

// Each test file runs in its own process, so the stubs reach only this one's console.
async function serve() {
  process.env.ANTHROPIC_API_KEY = "test-not-a-key";
  useBackend({ url: "http://localhost:8080", key: "console-service-key" });
  globalThis.fetch = (async (url: string | URL, init?: RequestInit) => {
    fetched.push({ url: String(url), method: init?.method });
    return backend();
  }) as typeof fetch;
  const { admin, CONSOLE_CATALOG_INPUT } = await import("../index.js");
  admin.express.serve(express());
  const route = admin.openApi.registeredSchemas.find(
    (schema) => toolNameOf(schema.path, admin.config.baseUrl) === TOOL,
  );
  assert.ok(route?.handler, "the Home tool is not registered");
  // What the HTTP route runs; the registry's copy is wrapped below.
  const handler = route.handler;
  // No database here: Home's queries get these rows.
  Object.assign(admin, {
    resource: () => ({
      dataConnector: {
        client: {
          query: async (sql: string, params?: unknown[]) => {
            queried.push(sql);
            queryParams.set(sql, params);
            return { rows: rowsFor(sql) };
          },
        },
      },
    }),
  });
  const audit = () => ({
    create: async (row: Row) => {
      audited.push(row);
      return { ok: true };
    },
  });
  pruneAssistantTools(admin, audit);
  const gate = assistantGate({
    catalog: catalogKeys(CONSOLE_CATALOG_INPUT),
    audit,
    turnsToday: async () => 0,
    prune: () => {},
  });
  return { admin, route, handler, gate };
}

// A turn's connection to @adminforth/mcp, as the agent opens it for the user who asked.
async function agentConnection(adminUser: unknown) {
  const { admin } = await home();
  return connectMcp(admin.getPluginByClassName("AdminForthMcpPlugin") as never, {
    adminUser: adminUser as never,
    sessionId: SESSION,
    requestUrl: admin.config.baseUrlSlashed,
    adminPublicOrigin: "http://console.invalid",
  });
}
let served: ReturnType<typeof serve> | undefined;
const home = () => (served ??= serve());

const user = (permissions: string[]) => ({
  pk: "a0b1c2d3-0000-4000-8000-000000000001",
  dbUser: { id: "a0b1c2d3-0000-4000-8000-000000000001", email: "ops@example.com", role: "operator" },
  permissions,
});

// A turn that passed the gate: narrowed to the read view, marked and audited.
async function asker(permissions: string[]) {
  const { gate } = await home();
  const adminUser = user(permissions);
  const turn = await gate({
    adminUser,
    extra: {
      requestUrl: "/admin/adminapi/v1/agent/response",
      body: { sessionId: SESSION, message: "What can we pay out?" },
    },
  });
  assert.deepEqual(turn, { allowed: true });
  return adminUser;
}

// What the model reads: the agent's own call path, response schema included.
async function ask(adminUser: unknown): Promise<string> {
  const connection = await agentConnection(adminUser);
  try {
    assert.ok(
      connection.tools.some((tool) => tool.name === TOOL),
      "the agent does not offer the Home tool",
    );
    return await connection.callTool(TOOL, {});
  } finally {
    await connection.close();
  }
}

// The unwrapped handler, as the HTTP route calls it.
async function handle(adminUser: unknown) {
  const { handler } = await home();
  const response = {
    status: 200,
    message: undefined as string | undefined,
    headers: [],
    setHeader() {},
    setStatus(code: number, message: string) {
      this.status = code;
      this.message = message;
    },
  };
  const output = await handler({
    adminUser,
    response,
    body: {},
    query: {},
    headers: {},
    cookies: [],
    requestUrl: `/admin/adminapi/v1${HOME_TOOL_PATH}`,
  } as never);
  return { status: response.status, message: response.message, output: output as any };
}

async function quietly<T>(run: () => Promise<T>): Promise<T> {
  const real = console.error;
  console.error = () => {};
  try {
    return await run();
  } finally {
    console.error = real;
  }
}

const lastRead = () =>
  audited.filter((row) => row.action === `admin_console.${READ_ACTION}`).at(-1) as
    { target_id?: string; metadata?: Row } | undefined;
const readRecord = () => ({ tool: lastRead()?.metadata?.tool, refused: lastRead()?.metadata?.refused });

test("the Home tool is on the allowlist, the agent sees exactly the allowlist, and the skill names it", async () => {
  reset();
  const { admin, route } = await home();
  assert.ok(ASSISTANT_TOOLS.includes(TOOL));
  assert.equal(route.path, `${admin.config.baseUrl}/adminapi/v1${HOME_TOOL_PATH}`);
  assert.equal(route.method, "get");
  assert.ok(route.request_schema && route.response_schema, "a tool needs both schemas");
  const connection = await agentConnection(user([WILDCARD]));
  const offered = connection.tools.map((tool) => tool.name).sort();
  await connection.close();
  // fetch_skill is the MCP plugin's own and reads only skill files.
  assert.deepEqual(offered, [...ASSISTANT_TOOLS, "fetch_skill"].sort());
  const skill = readFileSync(new URL("../../custom/skills/fiatless_console/SKILL.md", import.meta.url), "utf8");
  assert.match(skill, new RegExp(`\`${TOOL}\``), "the model loads only the tools its skill names");
});

// The assistant answers "where do I ...?" from its skill: a page or a door it does not know sends people the wrong way.
test("the skill maps every menu page by its link, and says who may press every door", async () => {
  const { admin } = await home();
  const skill = readFileSync(new URL("../../custom/skills/fiatless_console/SKILL.md", import.meta.url), "utf8");
  const section = (title: string) => {
    const start = skill.indexOf(`\n# ${title}\n`);
    assert.ok(start >= 0, `the skill has no ${title} section`);
    const end = skill.indexOf("\n# ", start + 1);
    return skill.slice(start, end === -1 ? undefined : end);
  };
  type MenuItem = { type?: string; label?: string; path?: string; resourceId?: string; children?: MenuItem[] };
  const flat = (items: MenuItem[]): MenuItem[] => items.flatMap((item) => [item, ...flat(item.children ?? [])]);
  const entries = flat(admin.config.menu as MenuItem[]).filter((item) => item.type !== "heading" && item.label);
  assert.ok(entries.length >= 13, `premise: the menu lists ${entries.length} pages`);
  const pages = entries.map(
    (item) => `${item.label} (${admin.config.baseUrl}${item.path ?? `/resource/${item.resourceId}`})`,
  );
  const mapped = [...section("Pages").matchAll(/^## (.+)$/gm)].map((match) => match[1]);
  assert.deepEqual([...mapped].sort(), [...pages].sort(), "the skill's pages and the menu differ");

  const doors = DOORS.map((door) => doorKey(door.door));
  const listed = [...section("Who may act").matchAll(/^- `([^`]+)`: \S/gm)].map((match) => match[1]);
  assert.deepEqual([...listed].sort(), [...doors].sort(), "the skill's doors and the console's differ");
});

test("without the assistant marker nothing is read, over HTTP or through the registry", async () => {
  reset();
  const http = await handle(user([WILDCARD]));
  assert.equal(http.status, 403);
  assert.equal(http.message, "Only an assistant turn may call this tool.");
  assert.match(await ask(user([WILDCARD])), /Only an assistant turn may call this tool/);
  assert.deepEqual(queried, []);
  assert.deepEqual(fetched, []);
});

test("a turn without custom:balances.read is refused before any read, and the refusal is audited", async () => {
  reset();
  // Neither the door nor payouts reach balances.
  const reader = await asker([ASSISTANT_KEY, "withdrawals:list", "withdrawals:show"]);
  assert.match(await ask(reader), /Your role does not hold custom:balances\.read/);
  assert.deepEqual(readRecord(), { tool: TOOL, refused: true });
  const http = await handle(reader);
  assert.equal(http.status, 403);
  assert.equal(http.message, `Your role does not hold ${BALANCES}`);
  assert.deepEqual(queried, []);
  assert.deepEqual(fetched, []);
});

test("a turn reads Home exactly as the page shows it, with no address, and the read is audited", async () => {
  reset();
  const owner = await asker([WILDCARD]);
  const read = await handle(owner);
  assert.equal(read.status, 200, read.message ?? "no error text");
  assert.deepEqual(read.output, {
    assets: [
      {
        symbol: "TRX",
        network: "Tron NILE",
        on_chain: EXACT,
        on_chain_partial: true,
        staked: "4000",
        ledger: { confirmed: "2000", held: "12.5", available: "1987.5" },
        transfer_refusal: null,
        transfer_refused_since: null,
        arriving: "7.000001",
        gap_state: "countable",
        gap: "61.889039",
        gap_reason_code: null,
        gap_reason: null,
      },
      {
        symbol: "USDT",
        network: "Tron NILE",
        on_chain: "10",
        on_chain_partial: false,
        staked: null,
        ledger: { confirmed: "0", held: "0", available: "0" },
        transfer_refusal: "token_refuses_the_treasury",
        transfer_refused_since: REFUSED_AT,
        arriving: "0",
        gap_state: "not_settled",
        gap: null,
        gap_reason_code: "movement_unconfirmed",
        gap_reason: "Waiting for a treasury movement to confirm",
      },
      {
        symbol: "EXTRA",
        network: "Tron NILE",
        on_chain: null,
        on_chain_partial: false,
        staked: null,
        ledger: null,
        transfer_refusal: null,
        transfer_refused_since: null,
        arriving: "3",
        gap_state: null,
        gap: null,
        gap_reason_code: null,
        gap_reason: null,
      },
    ],
    attention: [
      {
        id: PAYOUT,
        amount: "25.5",
        symbol: "USDT",
        network: "Tron NILE",
        status: "failed",
        failure_code: "node_rejected",
        waiting_since: FAILED_AT.toISOString(),
        waited: "2 h",
      },
    ],
    attention_total: 1,
    incidents: [
      {
        id: INCIDENT,
        amount: "-12.000000000000000001",
        symbol: "TRX",
        network: "Tron NILE",
        kind: "outside_outflow",
        detected_at: DETECTED_AT.toISOString(),
      },
    ],
  });
  // Every network's incidents, as the incidents route reads them for Home.
  assert.deepEqual(queryParams.get(OPEN_INCIDENTS_SQL), [null]);
  // One fixed backend path, nothing from the model in it.
  assert.deepEqual(
    fetched.map(({ url, method }) => [new URL(url).pathname + new URL(url).search, method]),
    [["/api/v1/admin/treasury", "GET"]],
  );

  audited.length = 0;
  const seen = await ask(owner);
  for (const value of [
    EXACT,
    "61.889039",
    "Waiting for a treasury movement to confirm",
    "node_rejected",
    PAYOUT,
    INCIDENT,
    "outside_outflow",
    "token_refuses_the_treasury",
    REFUSED_AT,
  ]) {
    assert.ok(seen.includes(value), `the model did not get ${value}:\n${seen}`);
  }
  for (const secret of [
    TREASURY_ADDRESS,
    DEPOSIT_ADDRESS,
    DESTINATION,
    COUNTED_BY,
    INCIDENT_HASH,
    "node.internal",
    "TSecretLastErrorAddress",
  ]) {
    assert.ok(!seen.includes(secret), `${secret} reached the model`);
  }
  assert.equal(audited.length, 1);
  assert.equal(lastRead()?.target_id, SESSION);
  assert.deepEqual(readRecord(), { tool: TOOL, refused: false });
});

test("the response schema lets out only listed fields and exact decimal strings", async () => {
  reset();
  const { admin, route } = await home();
  const { output } = await handle(await asker([WILDCARD]));
  const valid = (payload: unknown) => admin.openApi.validateResponseSchema(route, payload).valid;
  assert.equal(valid(output), true);
  const [asset] = output.assets;
  assert.equal(valid({ ...output, assets: [{ ...asset, address: TREASURY_ADDRESS }] }), false);
  assert.equal(
    valid({ ...output, assets: [{ ...asset, ledger: { ...asset.ledger, address: DEPOSIT_ADDRESS } }] }),
    false,
  );
  assert.equal(valid({ ...output, attention: [{ ...output.attention[0], destination_address: DESTINATION }] }), false);
  assert.equal(valid({ ...output, assets: [{ ...asset, on_chain: "1,000.5" }] }), false);
  assert.equal(valid({ ...output, assets: [{ ...asset, on_chain: 1000.5 }] }), false);
  assert.equal(valid({ ...output, assets: [{ ...asset, gap_state: "see T123 now" }] }), false);
});

test("a refusal off the backend's two codes, or a since that is no time, leaves as null", async () => {
  reset();
  const refused = (refusal: unknown, index: number) => ({
    ...NETWORKS[0].assets[1],
    asset_id: `${USDT.slice(0, -2)}${String(index).padStart(2, "0")}`,
    transfer_refusal: refusal,
  });
  const cases = [
    { code: DEPOSIT_ADDRESS, since: REFUSED_AT },
    { code: "a_future_cause", since: REFUSED_AT },
    { code: "node_refuses_the_transfer", since: DEPOSIT_ADDRESS },
    { code: "node_refuses_the_transfer", since: REFUSED_AT },
    null,
  ];
  backend = async () => Response.json({ networks: [{ ...NETWORKS[0], assets: cases.map(refused) }] });
  const owner = await asker([WILDCARD]);
  const read = await handle(owner);
  assert.equal(read.status, 200, read.message ?? "no error text");
  assert.deepEqual(
    (read.output.assets as Row[])
      .filter((asset) => asset.symbol === "USDT")
      .map((asset) => [asset.transfer_refusal, asset.transfer_refused_since]),
    [
      [null, null],
      [null, null],
      ["node_refuses_the_transfer", null],
      ["node_refuses_the_transfer", REFUSED_AT],
      [null, null],
    ],
  );
  assert.ok(!(await ask(owner)).includes(DEPOSIT_ADDRESS), "an address reached the model as a refusal");
  const skill = readFileSync(new URL("../../custom/skills/fiatless_console/SKILL.md", import.meta.url), "utf8");
  for (const code of ["token_refuses_the_treasury", "node_refuses_the_transfer"]) {
    assert.match(skill, new RegExp(`\`${code}\``), `the skill does not explain ${code}`);
  }
  assert.match(
    skill,
    /settle it with the issuer, and it lifts by itself once the token accepts the treasury's own transfer again/,
  );
});

test("a not-settled reason Home does not know leaves only as the fixed text, with no code", async () => {
  reset();
  const unsettled = (reason: unknown, index: number) => ({
    ...NETWORKS[0].assets[1],
    asset_id: `${USDT.slice(0, -2)}${String(index).padStart(2, "0")}`,
    not_settled_reason: reason,
  });
  const unknown = [
    `reading at ${DEPOSIT_ADDRESS}`,
    // Code-shaped, and still an address: bech32 and lowercase hex pass ^[a-z0-9_]{1,64}$.
    "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
    "0x52908400098527886e0f7030069857d2e4169ee7",
    "some_future_reason",
    "",
    null,
    7,
  ];
  backend = async () => Response.json({ networks: [{ ...NETWORKS[0], assets: unknown.map(unsettled) }] });
  const owner = await asker([WILDCARD]);
  const read = await handle(owner);
  assert.equal(read.status, 200, read.message ?? "no error text");
  const unsettledRows = (read.output.assets as Row[]).filter((asset) => asset.gap_state === "not_settled");
  assert.equal(unsettledRows.length, unknown.length);
  for (const asset of unsettledRows) {
    assert.deepEqual(
      [asset.gap_reason_code, asset.gap_reason],
      [null, "Not settled (unrecognised reason)"],
      JSON.stringify(asset),
    );
  }
  const seen = await ask(owner);
  for (const reason of unknown.filter((value) => typeof value === "string" && value !== "") as string[]) {
    assert.ok(!seen.includes(reason), `${reason} reached the model`);
  }

  // The schema holds the line too: a reason's text is Home's own wording or the fixed one, nothing else.
  const { admin, route } = await home();
  const valid = (reason: unknown) =>
    admin.openApi.validateResponseSchema(route, {
      ...read.output,
      assets: [{ ...read.output.assets[0], gap_reason: reason }],
    }).valid;
  assert.equal(valid("Waiting for a treasury movement to confirm"), true);
  assert.equal(valid(`Not settled (reading at ${DEPOSIT_ADDRESS})`), false);
});

test("a gap state or a failure code off the known lists leaves as null, an address included (F6)", async () => {
  reset();
  const BECH32 = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx";
  const EVM = "0x52908400098527886e0f7030069857d2e4169ee7";
  // Code-shaped, and still addresses: both pass ^[a-z0-9_]{1,64}$.
  const offList = [BECH32, EVM, "some_future_state", "constructor", "__proto__", "", 7, null];
  const known = ["none", "countable", "negative", "not_read", "not_settled"];
  const withGap = (gapState: unknown, index: number) => ({
    ...NETWORKS[0].assets[0],
    asset_id: `${TRX.slice(0, -2)}${String(index).padStart(2, "0")}`,
    gap_state: gapState,
  });
  backend = async () => Response.json({ networks: [{ ...NETWORKS[0], assets: [...offList, ...known].map(withGap) }] });
  const skill = readFileSync(new URL("../../custom/skills/fiatless_console/SKILL.md", import.meta.url), "utf8");
  for (const code of [...known, ...PAYOUT_FAILURE_CODES, ...PAYOUT_WAITING_CODES]) {
    assert.match(skill, new RegExp(`\`${code}\``), `the skill does not explain ${code}`);
  }
  const failures = [...offList, ...PAYOUT_FAILURE_CODES];
  // No arrivals, so every asset row is one of the above.
  rowsFor = (sql) =>
    sql === ATTENTION_SQL
      ? failures.map((failure_code) => ({ ...payout(), failure_code }))
      : sql === ARRIVING_SQL
        ? []
        : homeRows(sql);

  const owner = await asker([WILDCARD]);
  const read = await handle(owner);
  assert.equal(read.status, 200, read.message ?? "no error text");
  assert.deepEqual(
    read.output.assets.map((asset: Row) => asset.gap_state),
    [...offList.map(() => null), ...known],
  );
  assert.deepEqual(
    read.output.attention.map((item: Row) => item.failure_code),
    [...offList.map(() => null), ...PAYOUT_FAILURE_CODES],
  );
  const seen = await ask(owner);
  assert.match(seen, /network_not_wired/, "the model did not get the listed values");
  for (const value of [BECH32, EVM, "some_future_state", "constructor", "__proto__"]) {
    assert.ok(!seen.includes(value), `${value} reached the model`);
  }

  // The schema holds the same lists.
  const { admin, route } = await home();
  const valid = (asset: Row, item: Row) =>
    admin.openApi.validateResponseSchema(route, {
      ...read.output,
      assets: [{ ...read.output.assets[0], ...asset }],
      attention: [{ ...read.output.attention[0], ...item }],
    }).valid;
  assert.equal(valid({ gap_state: "negative" }, { failure_code: "network_not_wired" }), true);
  for (const address of [BECH32, EVM]) {
    assert.equal(valid({ gap_state: address }, {}), false, address);
    assert.equal(valid({}, { failure_code: address }), false, address);
  }
});

test("an address as a token's symbol or as a network's name never reaches the model (F9)", async () => {
  reset();
  const EVM = "0x52908400098527886e0f7030069857d2e4169ee7";
  const XRPL = "rPEPPER7kfTD9w2To4CQk6UCfuHM9c6GDY";
  const BECH32 = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx";
  // Longer than a symbol may be, though no address: still not passed on.
  const LONG = "SEVENTEEN_LETTERS";
  // Every word fits, the whole is past the cap.
  const WIDE = "Aaaaaaaaaaaaaaaa Bbbbbbbbbbbbbbbb Cccccccccccccccc Dddddddddddddddd";
  const STRANGER = "3c2d1e0f-9a8b-4c7d-8e6f-5a4b3c2d1e0f";
  const [trx, usdt] = NETWORKS[0].assets;
  // A token names itself: its contract's symbol() answers what it likes.
  backend = async () =>
    Response.json({
      networks: [
        { ...NETWORKS[0], assets: [{ ...trx, symbol: EVM }, usdt] },
        // A network the database does not name: only the backend's name, an address here, could label it.
        { network_id: STRANGER, name: XRPL, namespace: "xrpl", assets: [{ ...usdt, asset_id: EXTRA, symbol: LONG }] },
      ],
    });
  rowsFor = (sql) => {
    if (sql === ARRIVING_SQL)
      return [{ blockchain_id: NETWORK, chain_asset_id: INCIDENT, symbol: BECH32, amount: "3" }];
    if (sql === ATTENTION_SQL)
      return [
        { ...payout(), chain_asset_id: TRX },
        { ...payout(), chain_asset_id: USDT, chain_name: WIDE, network: "sepolia" },
      ];
    if (sql === OPEN_INCIDENTS_SQL) {
      return [
        { ...homeRows(sql)[0], symbol: XRPL },
        { ...homeRows(sql)[0], id: PAYOUT, symbol: "TRX", chain_name: EVM, network: null },
      ];
    }
    return homeRows(sql);
  };

  const owner = await asker([WILDCARD]);
  const read = await handle(owner);
  assert.equal(read.status, 200, read.message ?? "no error text");
  const pairs = (list: Row[]) => list.map((item) => [item.symbol, item.network]);
  assert.deepEqual(
    pairs(read.output.assets).sort(),
    [
      [null, "Tron NILE"],
      [null, "Tron NILE"],
      [null, null],
      ["USDT", "Tron NILE"],
    ].sort(),
  );
  assert.deepEqual(pairs(read.output.attention), [
    [null, "Tron NILE"],
    ["USDT", null],
  ]);
  assert.deepEqual(pairs(read.output.incidents), [
    [null, "Tron NILE"],
    ["TRX", null],
  ]);

  const seen = await ask(owner);
  assert.match(seen, /Tron NILE/, "the model did not get the database's own label");
  for (const value of [EVM, XRPL, BECH32, LONG, WIDE]) {
    assert.ok(!seen.includes(value), `${value} reached the model`);
  }

  // The schema holds the same line.
  const { admin, route } = await home();
  const valid = (asset: Row) =>
    admin.openApi.validateResponseSchema(route, { ...read.output, assets: [{ ...read.output.assets[0], ...asset }] })
      .valid;
  assert.equal(valid({ symbol: "USDT.e", network: "BNB Smart Chain testnet" }), true);
  for (const address of [EVM, XRPL, BECH32, TREASURY_ADDRESS]) {
    assert.equal(valid({ symbol: address }), false, `symbol ${address}`);
    assert.equal(valid({ network: address }), false, `network ${address}`);
    assert.equal(valid({ network: `Tron ${address}` }), false, `network Tron ${address}`);
  }
  assert.equal(valid({ symbol: LONG }), false);
  assert.equal(valid({ network: WIDE }), false);
  const incident = (item: Row) =>
    admin.openApi.validateResponseSchema(route, {
      ...read.output,
      incidents: [{ ...read.output.incidents[1], ...item }],
    }).valid;
  const attention = (item: Row) =>
    admin.openApi.validateResponseSchema(route, {
      ...read.output,
      attention: [{ ...read.output.attention[0], ...item }],
    }).valid;
  for (const check of [incident, attention]) {
    assert.equal(check({ symbol: "TRX", network: "Tron NILE" }), true);
    assert.equal(check({ symbol: EVM }), false);
    assert.equal(check({ network: EVM }), false);
  }
});

test("payouts need withdrawals:list, and list at most 50 of the total", async () => {
  reset();
  const balancesOnly = await handle(await asker([ASSISTANT_KEY, BALANCES]));
  assert.equal(balancesOnly.status, 200);
  assert.equal(balancesOnly.output.attention, null);
  assert.equal(balancesOnly.output.attention_total, null);
  assert.ok(!queried.includes(ATTENTION_SQL), "payouts were read for a role that cannot list them");

  rowsFor = (sql) => (sql === ATTENTION_SQL ? Array.from({ length: 51 }, payout) : homeRows(sql));
  const many = await handle(await asker([WILDCARD]));
  assert.equal(many.output.attention.length, 50);
  assert.equal(many.output.attention_total, 51);
});

test("arriving and payouts that cannot be read are unknown; the balances still answer", async () => {
  reset();
  rowsFor = (sql) => {
    if (sql === ARRIVING_SQL || sql === ATTENTION_SQL || sql === OPEN_INCIDENTS_SQL)
      throw new Error("permission denied for view customer_payments");
    return homeRows(sql);
  };
  const owner = await asker([WILDCARD]);
  const read = await quietly(() => handle(owner));
  assert.equal(read.status, 200);
  assert.deepEqual(
    read.output.assets.map((asset: Row) => [asset.symbol, asset.arriving]),
    [
      ["TRX", null],
      ["USDT", null],
    ],
  );
  assert.equal(read.output.attention, null);
  assert.equal(read.output.incidents, null);
  assert.doesNotMatch(JSON.stringify(read.output), /permission denied/);
});

test("without the treasury or its SQL there are no figures, and the cause stays in the log", async () => {
  const causes: [string, () => void][] = [
    [
      "backend refusal",
      () => {
        backend = async () => Response.json({ error: "private backend detail" }, { status: 502 });
      },
    ],
    [
      "backend down",
      () => {
        backend = async () => {
          throw new Error("private backend detail");
        };
      },
    ],
    [
      "no networks",
      () => {
        backend = async () => Response.json({ detail: "private backend detail" });
      },
    ],
    [
      "treasury SQL",
      () => {
        rowsFor = (sql) => {
          if (sql === TREASURY_SQL) throw new Error("private backend detail");
          return homeRows(sql);
        };
      },
    ],
  ];
  for (const [cause, arrange] of causes) {
    reset();
    arrange();
    const owner = await asker([WILDCARD]);
    const read = await quietly(() => handle(owner));
    assert.equal(read.status, 503, cause);
    assert.equal(read.message, "The Home figures are unavailable.", cause);
    const seen = await quietly(() => ask(owner));
    assert.match(seen, /The Home figures are unavailable/, cause);
    assert.doesNotMatch(JSON.stringify(read) + seen, /private backend detail/, cause);
  }
});
