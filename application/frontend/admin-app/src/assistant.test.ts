import test from "node:test";
import assert from "node:assert/strict";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import express from "express";
import { detectUserLanguage } from "@adminforth/agent/dist/domain/languageDetect.js";
import { connectMcp } from "@adminforth/agent/dist/tools/mcpConnection.js";
import { AgentToolProvider } from "@adminforth/agent/dist/tools/agentToolProvider.js";
import { AdminForthApiTools } from "@adminforth/mcp/dist/apiTools.js";
import { McpResourceVisibility } from "@adminforth/mcp/dist/resourceVisibility.js";

import {
  ASK_ACTION,
  ASSISTANT_KEY,
  ASSISTANT_TOOLS,
  CHAT_CHARTS,
  CHAT_SANITIZE,
  DAILY_TURN_CAP,
  DEFAULT_MODELS,
  MAX_MODEL_CALLS,
  AGENT_BASE_TOOLS,
  QUESTION_ROUTES,
  READ_ACTION,
  SYSTEM_PROMPT,
  TURN_PROMPT_BYTES,
  ZOD_JITLESS,
  NOT_A_TURN,
  admitTurn,
  assistantFence,
  assistantGate,
  assistantPlugins,
  assistantSettings,
  assistantView,
  closeAssistant,
  completionAdapterFor,
  withAllowedBaseTools,
  type SqlPool,
} from "./assistant.js";
import type { McpToolResult } from "./mcp.js";
import { DOORS, WILDCARD, catalogKeys, doorKey, fieldKey } from "./permissions.js";
import { seedRoleGrants } from "./seedRoles.js";
import { ASSISTANT_DOOR } from "../custom/lib/assistantGate.js";

const AGENT = "/admin/adminapi/v1/agent";
const SESSION = "5d0c8a8e-2b7a-4c1e-9d3f-0a1b2c3d4e5f";
const CATALOG = new Set([
  "withdrawals:list",
  "withdrawals:show",
  "withdrawals:create",
  "admin_users:list",
  "agent_turns:list",
  "page:/overview",
  fieldKey("withdrawals", "destination_address"),
  doorKey("reference.read"),
  doorKey("withdrawals.create"),
]);

const user = (permissions: string[]) => ({
  pk: "a0b1c2d3-0000-4000-8000-000000000001",
  dbUser: { id: "a0b1c2d3-0000-4000-8000-000000000001", email: "ops@example.com", role: "operator" },
  permissions,
});

type Row = Record<string, unknown> & { metadata?: Record<string, unknown> };

function harness(options: { turns?: number; turnsError?: Error; accept?: (row: Row) => boolean } = {}) {
  const rows: Row[] = [];
  const audit = () => ({
    async create(row: Row) {
      if (options.accept && !options.accept(row))
        return { ok: false, error: "permission denied for table audit_events" };
      rows.push(row);
      return { ok: true };
    },
  });
  // admitTurn's contract: a count that fails throws, a reached cap writes nothing, a row the store refuses throws.
  const hook = assistantGate({
    catalog: CATALOG,
    admitTurn: async (row) => {
      if (options.turnsError) throw options.turnsError;
      if ((options.turns ?? 0) >= DAILY_TURN_CAP) return false;
      const written = await audit().create(row);
      if (!written.ok) throw new Error(written.error);
      return true;
    },
  });
  return { hook, audit, rows };
}

// The assistant's MCP connection as the agent opens it for the user who asked.
const agentSession = (adminUser: unknown) =>
  ({ adminUser, connection: { id: `agent:${SESSION}`, name: "AdminForth Agent" }, readOnly: true }) as never;
const READ_TOOL = { name: "get_resource_data", annotations: { readOnlyHint: true } };
const answered =
  (output: unknown): (() => Promise<McpToolResult>) =>
  async () => ({ output, isError: false });

const turn = (adminUser: unknown, body: Record<string, unknown> = { sessionId: SESSION, message: "why?" }) => ({
  adminUser,
  extra: { requestUrl: `${AGENT}/response`, body },
});

function response() {
  return {
    status: 200,
    message: undefined as string | undefined,
    setStatus(code: number, message: string) {
      this.status = code;
      this.message = message;
    },
  };
}

// Each test file runs in its own process, so the key reaches only this one's console.
let served: Promise<typeof import("./index.js")> | undefined;
function consoleWithAssistant() {
  served ??= (async () => {
    process.env.ANTHROPIC_API_KEY = "test-not-a-key";
    const loaded = await import("./index.js");
    loaded.admin.express.serve(express());
    return loaded;
  })();
  return served;
}

test("an empty key for the chosen provider installs nothing", () => {
  assert.deepEqual(assistantPlugins({}), []);
  assert.equal(assistantSettings({ ANTHROPIC_API_KEY: "  " }), null);
  assert.equal(assistantSettings({ OPENAI_API_KEY: "sk-test" }), null);
  assert.equal(assistantSettings({ CONSOLE_ASSISTANT_PROVIDER: "openai", ANTHROPIC_API_KEY: "sk-test" }), null);
  assert.equal(assistantSettings({ CONSOLE_ASSISTANT_PROVIDER: "gemini", ANTHROPIC_API_KEY: "sk-test" }), null);
});

// The log quoted the setting's value, which may be a secret pasted into the wrong variable.
test("an unknown provider is named by its setting and the allowed values, never by its value", (t) => {
  const logged = t.mock.method(console, "error", () => {});
  assert.equal(
    assistantSettings({ CONSOLE_ASSISTANT_PROVIDER: "AdPw9c26-Sentinel", ANTHROPIC_API_KEY: "sk-test" }),
    null,
  );
  const lines = logged.mock.calls.map((call) => String(call.arguments.join(" ")));
  assert.deepEqual(lines, ["CONSOLE_ASSISTANT_PROVIDER must be anthropic or openai; the assistant is off."]);
  assert.ok(!lines.join("\n").toLowerCase().includes("sentinel"), "the value reached the log");
});

test("CONSOLE_ASSISTANT_ENABLED=false installs nothing whatever key is set; unset or true leaves the key to decide", (t) => {
  const logged = t.mock.method(console, "error", () => {});
  const keys = { ANTHROPIC_API_KEY: "sk-test", OPENAI_API_KEY: "sk-test" };
  for (const off of ["false", " FALSE ", "False"]) {
    assert.equal(assistantSettings({ ...keys, CONSOLE_ASSISTANT_ENABLED: off }), null, off);
    assert.equal(
      assistantSettings({ ...keys, CONSOLE_ASSISTANT_PROVIDER: "openai", CONSOLE_ASSISTANT_ENABLED: off }),
      null,
      off,
    );
    assert.deepEqual(assistantPlugins({ ...keys, CONSOLE_ASSISTANT_ENABLED: off }), [], off);
  }
  assert.deepEqual(logged.mock.calls, [], "switching it off is not an error");
  // Positive half: an assistant that never turns on would satisfy the assertions above.
  for (const on of [undefined, "", "  ", "true", " TRUE "]) {
    assert.equal(assistantSettings({ ...keys, CONSOLE_ASSISTANT_ENABLED: on })?.provider, "anthropic", String(on));
  }
  // The agent alone: its tools come from the console's own @adminforth/mcp (src/mcp.ts).
  assert.deepEqual(
    assistantPlugins({ ...keys, CONSOLE_ASSISTANT_ENABLED: "true" }).map((plugin) => plugin.constructor.name),
    ["AdminForthAgentPlugin"],
  );
});

test("a switch value that is neither true nor false turns the assistant off and is never logged", (t) => {
  const logged = t.mock.method(console, "error", () => {});
  for (const value of ["0", "no", "off", "flase", "AdPw9c26-Sentinel"]) {
    assert.equal(assistantSettings({ ANTHROPIC_API_KEY: "sk-test", CONSOLE_ASSISTANT_ENABLED: value }), null, value);
  }
  const lines = logged.mock.calls.map((call) => String(call.arguments.join(" ")));
  assert.deepEqual(new Set(lines), new Set(["CONSOLE_ASSISTANT_ENABLED must be true or false; the assistant is off."]));
  assert.ok(!lines.join("\n").toLowerCase().includes("sentinel"), "the value reached the log");
});

test("switched off, every assistant path answers 404, a GET included, and no other path is closed", async (t) => {
  const app = express();
  closeAssistant(app, "/admin");
  // Stands in for AdminForth's SPA catch-all, which answers any GET under the base with its page.
  app.use((_req, res) => {
    res.status(200).send("spa");
  });
  const server = app.listen(0, "127.0.0.1");
  t.after(() => server.close());
  await once(server, "listening");
  const base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  for (const [method, path] of [
    ["POST", `${AGENT}/response`],
    ["POST", `${AGENT}/get-sessions`],
    ["GET", "/admin/adminapi/v1/assistant/home_overview"],
    ["GET", "/ADMIN/adminapi/v1/Agent/response/"],
  ]) {
    assert.equal((await fetch(`${base}${path}`, { method })).status, 404, `${method} ${path}`);
  }
  for (const path of ["/admin/adminapi/v1/get_resource_data", "/admin/adminapi/v1/agentx", "/admin/overview"]) {
    assert.equal((await fetch(`${base}${path}`)).status, 200, path);
  }
  // The console closes them exactly when no plugin is installed, and registers the Home tool exactly when one is.
  const index = readFileSync(new URL("./index.ts", import.meta.url), "utf8");
  assert.match(index, /^ {2}if \(assistant\.length === 0\) closeAssistant\(app, CONSOLE_BASE_URL\);$/m);
  assert.match(index, /^if \(assistant\.length > 0\) registerAssistantHomeTool\(admin\);$/m);
  assert.equal(index.match(/registerAssistantHomeTool\(|closeAssistant\(/g)?.length, 2);
});

test("Claude is the default provider; the provider and the model come from the environment", () => {
  assert.deepEqual(assistantSettings({ ANTHROPIC_API_KEY: "sk-test" }), {
    provider: "anthropic",
    model: "claude-sonnet-5",
    apiKey: "sk-test",
  });
  assert.deepEqual(assistantSettings({ CONSOLE_ASSISTANT_PROVIDER: " OpenAI ", OPENAI_API_KEY: "sk-test" }), {
    provider: "openai",
    model: "gpt-6-luna",
    apiKey: "sk-test",
  });
  assert.equal(
    assistantSettings({ ANTHROPIC_API_KEY: "sk-test", CONSOLE_ASSISTANT_MODEL: "claude-opus-5-5" })?.model,
    "claude-opus-5-5",
  );
});

test("Claude runs with adaptive thinking at low effort, and sends no sampling parameters", async () => {
  const adapter = completionAdapterFor({
    provider: "anthropic",
    model: DEFAULT_MODELS.anthropic,
    apiKey: "test-not-a-key",
  });
  for (const purpose of ["primary", "summary"] as const) {
    const params = (await adapter.getLangChainAgentSpec({ maxTokens: 16000, purpose })).model.invocationParams(
      {},
    ) as Record<string, unknown>;
    assert.equal(params.model, "claude-sonnet-5");
    assert.deepEqual(params.thinking, { type: "adaptive" }, purpose);
    assert.deepEqual(params.output_config, { effort: "low" }, purpose);
    for (const sampling of ["temperature", "top_k", "top_p"])
      assert.equal(params[sampling], undefined, `${purpose} sends ${sampling}`);
  }
});

test("OpenAI runs at low reasoning effort on every call, summaries included", async () => {
  const adapter = completionAdapterFor({ provider: "openai", model: DEFAULT_MODELS.openai, apiKey: "test-not-a-key" });
  for (const purpose of ["primary", "summary"] as const) {
    const params = (await adapter.getLangChainAgentSpec({ maxTokens: 16000, purpose })).model.invocationParams(
      {},
    ) as Record<string, unknown>;
    assert.equal(params.model, "gpt-6-luna");
    assert.equal((params.reasoning as { effort?: string }).effort, "low", purpose);
    assert.equal(params.temperature, undefined);
  }
});

// The agent catches a failed language check and answers in its default language, so a provider SDK that breaks the
// check fails nothing else: a scripted stand-in answers each provider's structured output in the API's own shape.
test("the language check reads its structured answer through each provider's SDK", async (t) => {
  const answer = JSON.stringify({ language: "Ukrainian", code: "UK", ambiguous: false });
  const calls: { url?: string; body: Record<string, unknown> }[] = [];
  const standIn = createServer(async (request, response) => {
    let raw = "";
    for await (const chunk of request) raw += chunk;
    calls.push({ url: request.url, body: JSON.parse(raw) });
    response.setHeader("content-type", "application/json");
    const usage = { input_tokens: 1, output_tokens: 1 };
    const text = { type: "output_text", text: answer, annotations: [] };
    const message = { type: "message", id: "msg_1", status: "completed", role: "assistant", content: [text] };
    response.end(
      JSON.stringify(
        request.url === "/v1/responses"
          ? { id: "resp_1", object: "response", created_at: 0, status: "completed", output: [message], usage }
          : { id: "msg_1", type: "message", role: "assistant", content: [{ type: "text", text: answer }], usage },
      ),
    );
  });
  standIn.listen(0, "127.0.0.1");
  await once(standIn, "listening");
  const base = `http://127.0.0.1:${(standIn.address() as AddressInfo).port}`;
  const saved = { ANTHROPIC_BASE_URL: process.env.ANTHROPIC_BASE_URL, OPENAI_BASE_URL: process.env.OPENAI_BASE_URL };
  t.after(() => {
    for (const [name, value] of Object.entries(saved)) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
    standIn.close();
  });
  process.env.ANTHROPIC_BASE_URL = base;
  process.env.OPENAI_BASE_URL = `${base}/v1`;

  // Where each API takes the structured output's format.
  for (const [provider, path, field] of [
    ["anthropic", "/v1/messages", "output_config"],
    ["openai", "/v1/responses", "text"],
  ] as const) {
    calls.length = 0;
    const adapter = completionAdapterFor({ provider, model: DEFAULT_MODELS[provider], apiKey: "test-not-a-key" });
    assert.deepEqual(
      await detectUserLanguage(adapter as never, "Скільки платежів прийшло сьогодні?"),
      { language: "Ukrainian", code: "UK", ambiguous: false },
      provider,
    );
    assert.deepEqual(
      calls.map((call) => [call.url, (call.body[field] as { format?: { type?: unknown } } | undefined)?.format?.type]),
      [[path, "json_schema"]],
      provider,
    );
  }
});

test("the read view holds reads only: no field keys, no writes, no identity, no transcripts", async () => {
  const { CONSOLE_CATALOG_INPUT } = await consoleWithAssistant();
  const catalog = catalogKeys(CONSOLE_CATALOG_INPUT);
  const view = assistantView(new Set([WILDCARD]), catalog);
  for (const key of [
    "payments:list",
    "withdrawals:show",
    "deposit_wallets:filter",
    "custom:reference.read",
    "custom:balances.read",
  ]) {
    assert.ok(view.includes(key), `${key} is missing from the view of *`);
  }
  for (const key of view) {
    assert.match(key, /^([a-z0-9_]+:(list|show|filter)|custom:(reference|balances)\.read)$/);
    assert.doesNotMatch(key, /^(admin_users|admin_roles|agent_sessions|agent_turns):/);
  }
  for (const key of catalog) {
    if (
      /^[a-z0-9_]+:(list|show|filter)$/.test(key) &&
      !/^(admin_users|admin_roles|agent_sessions|agent_turns):/.test(key)
    ) {
      assert.ok(view.includes(key), `${key} is readable but missing from the view`);
    }
  }
  assert.deepEqual(
    assistantView(
      new Set([
        ASSISTANT_KEY,
        "withdrawals:list",
        "withdrawals:create",
        "admin_users:list",
        "agent_turns:show",
        "page:/overview",
        fieldKey("withdrawals", "destination_address"),
        doorKey("withdrawals.create"),
      ]),
      catalog,
    ),
    ["withdrawals:list"],
  );
});

test("requests outside /agent/ pass the gate untouched, an AI client's MCP request too", async () => {
  const { hook, rows } = harness();
  for (const requestUrl of ["/admin/adminapi/v1/get_resource_data", "/admin/adminapi/v1/mcp"]) {
    const operator = user(["withdrawals:list", "withdrawals:create"]);
    assert.deepEqual(await hook({ adminUser: operator, extra: { requestUrl } }), { allowed: true });
    assert.deepEqual(operator.permissions, ["withdrawals:list", "withdrawals:create"]);
  }
  assert.equal(rows.length, 0);
});

test("every agent route needs custom:assistant.use, however its path is spelled", async () => {
  const { hook } = harness();
  for (const url of [
    `${AGENT}/get-sessions`,
    "/ADMIN/adminapi/v1/Agent/Get-Sessions/",
    "/admin/adminapi/v1//agent/get-sessions?limit=5",
    "/admin/adminapi/v1/agent/%67et-sessions",
    "/admin/adminapi/v1/agent/%E0%A4%A",
  ]) {
    const refused = await hook({
      adminUser: user(["withdrawals:list", "custom:balances.read"]),
      extra: { requestUrl: url },
    });
    assert.equal(refused.allowed, false, url);
    assert.deepEqual(
      await hook({ adminUser: user([ASSISTANT_KEY]), extra: { requestUrl: url } }),
      { allowed: true },
      url,
    );
  }
  assert.equal((await hook({ extra: { requestUrl: `${AGENT}/get-sessions` } })).allowed, false);
});

test("an agent route narrows the session to the read view", async () => {
  const { hook, rows } = harness();
  const admin = user([WILDCARD]);
  assert.deepEqual(await hook({ adminUser: admin, extra: { requestUrl: `${AGENT}/get-sessions` } }), { allowed: true });
  assert.deepEqual(admin.permissions, ["custom:reference.read", "withdrawals:list", "withdrawals:show"]);
  assert.equal(rows.length, 0, "listing conversations is not a turn");
});

test("a turn is audited before the model runs, with no message text", async () => {
  const { hook, rows } = harness();
  const message = "why is payout 7 waiting? TSECRETADDRESS";
  const allowed = await hook(
    turn(user([WILDCARD]), {
      sessionId: SESSION,
      message,
      mode: "claude-sonnet-5",
      currentPage: { path: "/resource/withdrawals/show/7", fullPath: "/resource/withdrawals/show/7?q=TSECRETADDRESS" },
    }),
  );
  assert.deepEqual(allowed, { allowed: true });
  assert.equal(rows.length, 1);
  assert.equal(rows[0].action, `admin_console.${ASK_ACTION}`);
  assert.equal(rows[0].actor_id, "ops@example.com");
  assert.equal(rows[0].target_type, "assistant_session");
  assert.equal(rows[0].target_id, SESSION);
  assert.deepEqual(rows[0].metadata, {
    mode: "claude-sonnet-5",
    page: "/resource/withdrawals/show/7",
    message_chars: message.length,
    actor_role: "operator",
    actor_account_id: "a0b1c2d3-0000-4000-8000-000000000001",
  });
  assert.ok(!JSON.stringify(rows).includes("TSECRETADDRESS"));

  await hook(
    turn(user([WILDCARD]), {
      sessionId: SESSION,
      message: "",
      mode: "a\nb",
      currentPage: { path: "/x?filter=TSECRETADDRESS" },
    }),
  );
  assert.deepEqual(rows[1].metadata, {
    mode: null,
    page: null,
    message_chars: 0,
    actor_role: "operator",
    actor_account_id: "a0b1c2d3-0000-4000-8000-000000000001",
  });
});

test("the model gets the page's path, never its query string", async () => {
  const { hook } = harness();
  const currentPage = {
    path: "/admin/resource/payments",
    fullPath: "/admin/resource/payments?filter__deposit_address__eq=TSECRETADDRESS#top",
    title: "Payments",
    url: "https://console.example/admin/resource/payments?filter__deposit_address__eq=TSECRETADDRESS",
  };
  assert.deepEqual(await hook(turn(user([WILDCARD]), { sessionId: SESSION, message: "?", currentPage })), {
    allowed: true,
  });
  assert.deepEqual(currentPage, {
    path: "/admin/resource/payments",
    fullPath: "/admin/resource/payments",
    title: "Payments",
    url: "https://console.example/admin/resource/payments",
  });

  const unparsable = {
    path: "/admin/overview",
    fullPath: "/admin/overview?x=TSECRETADDRESS",
    title: "Home",
    url: "not a url TSECRETADDRESS",
  };
  await hook(turn(user([WILDCARD]), { sessionId: SESSION, message: "?", currentPage: unparsable }));
  assert.ok(!JSON.stringify(unparsable).includes("TSECRETADDRESS"));
});

test("a turn without a conversation id is refused and not audited", async () => {
  const { hook, rows } = harness();
  for (const body of [{}, { sessionId: "not-a-uuid" }, { sessionId: 7 }]) {
    assert.equal((await hook(turn(user([WILDCARD]), body))).allowed, false, JSON.stringify(body));
  }
  assert.equal(rows.length, 0);
});

test("the daily cap refuses the 101st turn and records nothing for it", async () => {
  const last = harness({ turns: DAILY_TURN_CAP - 1 });
  assert.deepEqual(await last.hook(turn(user([WILDCARD]))), { allowed: true });
  const over = harness({ turns: DAILY_TURN_CAP });
  assert.equal((await over.hook(turn(user([WILDCARD])))).allowed, false);
  assert.equal(over.rows.length, 0);
  assert.equal(DAILY_TURN_CAP, 100);
});

// A pg pool client that answers the day's count and fails where told; each statement is named by what it does.
function turnPool(options: { turns?: number; failOn?: string; rollbackFails?: boolean } = {}) {
  const sent: { name: string; sql: string; values?: unknown[] }[] = [];
  const released: unknown[] = [];
  const nameOf = (sql: string) =>
    /pg_advisory_xact_lock/.test(sql)
      ? "lock"
      : /count\(\*\)/.test(sql)
        ? "count"
        : /^\s*INSERT/.test(sql)
          ? "insert"
          : sql;
  const pool: SqlPool = {
    connect: async () => ({
      async query(sql: string, values?: unknown[]) {
        const name = nameOf(sql);
        sent.push({ name, sql, values });
        if (name === options.failOn || (name === "ROLLBACK" && options.rollbackFails)) {
          throw new Error(`${name} failed`);
        }
        return { rows: name === "count" ? [{ turns: options.turns ?? 0 }] : [] };
      },
      release: (error?: Error) => void released.push(error ?? null),
    }),
  };
  return { pool, sent, released, names: () => sent.map((statement) => statement.name) };
}

test("a question is admitted under its asker's lock: the lock, then a fresh count, then its row, in one transaction", async () => {
  const row = {
    id: "9f8e7d6c-0000-4000-8000-00000000a5c1",
    actor_type: "admin_user",
    actor_id: "ops@example.com",
    action: `admin_console.${ASK_ACTION}`,
    target_type: "assistant_session",
    target_id: SESSION,
    before_state: null,
    after_state: null,
    metadata: { mode: null, page: null, message_chars: 4, actor_role: "operator" },
    request_id: "5e0b1c2d-0000-4000-8000-0000000000aa",
    source_ip: "198.51.100.7",
    user_agent: "Mozilla/5.0 (console test)",
  };
  const last = turnPool({ turns: DAILY_TURN_CAP - 1 });
  assert.equal(await admitTurn(last.pool, row), true);
  assert.deepEqual(last.names(), ["BEGIN", "lock", "count", "insert", "COMMIT"]);
  assert.match(last.sent[1].sql, /hashtextextended\('fiatless:assistant_turns:' \|\| \$1, 0\)/);
  assert.deepEqual(last.sent[1].values, [row.actor_id]);
  assert.deepEqual(last.sent[2].values, [row.action, row.actor_id]);
  assert.deepEqual(last.sent[3].values, Object.values(row));
  assert.deepEqual(last.released, [null]);

  const over = turnPool({ turns: DAILY_TURN_CAP });
  assert.equal(await admitTurn(over.pool, row), false);
  assert.deepEqual(over.names(), ["BEGIN", "lock", "count", "COMMIT"]);
  assert.deepEqual(over.released, [null]);
});

test("a failed statement rolls the question back and refuses it; a connection that cannot roll back is dropped", async () => {
  const row = { actor_id: "ops@example.com", action: `admin_console.${ASK_ACTION}` };
  for (const failOn of ["lock", "count", "insert", "COMMIT"]) {
    const failing = turnPool({ failOn });
    await assert.rejects(admitTurn(failing.pool, row), new RegExp(`${failOn} failed`));
    assert.equal(failing.names().at(-1), "ROLLBACK", failOn);
    assert.deepEqual(failing.released, [null], failOn);
  }
  const broken = turnPool({ failOn: "insert", rollbackFails: true });
  await assert.rejects(admitTurn(broken.pool, row), /insert failed/);
  assert.equal(broken.released.length, 1);
  assert.match(String(broken.released[0]), /ROLLBACK failed/);
});

test("a steer is a question: audited without its text before it reaches the running turn, and capped", async () => {
  const { hook, rows } = harness();
  const steer = (body: Record<string, unknown>) => ({
    adminUser: user([WILDCARD]),
    extra: { requestUrl: `${AGENT}/steer`, body },
  });
  const message = "only payouts over 1 BTC TSECRETADDRESS";
  assert.deepEqual(await hook(steer({ sessionId: SESSION, message })), { allowed: true });
  assert.equal(rows.length, 1);
  assert.equal(rows[0].action, `admin_console.${ASK_ACTION}`);
  assert.equal(rows[0].target_id, SESSION);
  assert.deepEqual(rows[0].metadata, {
    mode: null,
    page: null,
    message_chars: message.length,
    actor_role: "operator",
    actor_account_id: "a0b1c2d3-0000-4000-8000-000000000001",
  });
  assert.ok(!JSON.stringify(rows).includes("TSECRETADDRESS"));
  assert.equal((await hook(steer({ message }))).allowed, false, "a steer without a conversation id");
  const over = harness({ turns: DAILY_TURN_CAP });
  assert.equal((await over.hook(steer({ sessionId: SESSION, message }))).allowed, false);
  assert.equal(over.rows.length, 0);
});

test("an unrecorded turn does not run: a failed audit write or count refuses it", async () => {
  for (const failing of [harness({ accept: () => false }), harness({ turnsError: new Error("connection refused") })]) {
    const asker = user([WILDCARD]);
    assert.equal((await failing.hook(turn(asker))).allowed, false);
    let ran = false;
    const result = await assistantFence(failing.audit).call(READ_TOOL, {}, agentSession(asker), async () => {
      ran = true;
      return { output: { data: [] }, isError: false };
    });
    assert.deepEqual(result, { output: { error: NOT_A_TURN }, isError: true }, "a refused turn unlocked the tools");
    assert.equal(ran, false);
  }
});

test("a tool refuses any caller that is not an audited assistant turn", async () => {
  const { hook, audit } = harness();
  let calls = 0;
  const run = async () => {
    calls += 1;
    return { output: { data: [] }, isError: false };
  };
  const listing = user([WILDCARD]);
  await hook({ adminUser: listing, extra: { requestUrl: `${AGENT}/get-sessions` } });
  for (const adminUser of [user([WILDCARD]), listing]) {
    const result = await assistantFence(audit).call(
      READ_TOOL,
      { resourceId: "withdrawals" },
      agentSession(adminUser),
      run,
    );
    assert.deepEqual(result, { output: { error: NOT_A_TURN }, isError: true });
  }
  assert.equal(calls, 0);
});

test("each read is audited with field names, never values", async () => {
  const { hook, audit, rows } = harness();
  const asker = user([WILDCARD]);
  await hook(turn(asker));
  const fence = assistantFence(audit);
  const args = {
    resourceId: "withdrawals",
    source: "list",
    filters: [
      { field: "status", operator: "eq", value: "SECRET-VALUE" },
      {
        operator: "or",
        subFilters: [
          { field: "failure_code", operator: "eq", value: "x" },
          { field: "amount", rightField: "fee" },
        ],
      },
      { field: "bad name; DROP", operator: "eq", value: 1 },
    ],
    sort: [{ field: "created_at", direction: "desc" }],
  };
  const result = await fence.call(READ_TOOL, args, agentSession(asker), answered({ data: [{ id: 1 }, { id: 2 }] }));
  assert.deepEqual(result, { output: { data: [{ id: 1 }, { id: 2 }] }, isError: false });
  const read = rows.at(-1)!;
  assert.equal(read.action, `admin_console.${READ_ACTION}`);
  assert.equal(read.target_id, SESSION);
  assert.deepEqual(read.metadata, {
    tool: "get_resource_data",
    resource_id: "withdrawals",
    source: "list",
    filter_fields: ["status", "failure_code", "amount", "fee", "invalid"],
    sort_fields: ["created_at"],
    rows: 2,
    refused: false,
    actor_role: "operator",
    actor_account_id: "a0b1c2d3-0000-4000-8000-000000000001",
  });
  assert.ok(!JSON.stringify(rows).includes("SECRET-VALUE"));

  await fence.call(READ_TOOL, { resourceId: "admin_users" }, agentSession(asker), async () => ({
    output: { error: "Resource admin_users not found" },
    isError: true,
  }));
  assert.equal(rows.at(-1)!.metadata?.refused, true);
});

test("a read that cannot be recorded never reaches the model", async () => {
  const { hook, audit } = harness({ accept: (row) => row.action === `admin_console.${ASK_ACTION}` });
  const asker = user([WILDCARD]);
  await hook(turn(asker));
  const result = await assistantFence(audit).call(
    READ_TOOL,
    { resourceId: "payments" },
    agentSession(asker),
    answered({ data: [{ customer: "acme" }] }),
  );
  assert.equal(result.isError, true);
  assert.ok(!JSON.stringify(result).includes("acme"));
});

test("the assistant's connection lists only its allowlisted tools and the skill text", () => {
  const fence = assistantFence(() => ({ create: async () => ({ ok: true }) }));
  const offered = [
    ...ASSISTANT_TOOLS,
    "fetch_skill",
    "create_record",
    "update_record",
    "delete_record",
    "start_custom_action",
    "aggregate",
    "get_resources_list",
    "plugin_UserSessionsPlugin_revoke",
  ];
  assert.deepEqual(
    offered.filter((name) => fence.allows({ name })),
    [...ASSISTANT_TOOLS, "fetch_skill"],
  );
});

test("with a key the plugin is installed, its chat behind AssistantGate and its CDN scripts gone", async () => {
  const { admin } = await consoleWithAssistant();
  assert.ok(admin.activatedPlugins.some((plugin) => plugin.constructor.name === "AdminForthAgentPlugin"));
  const header = admin.config.customization.globalInjections.header;
  assert.ok(
    !header.some((injection) => injection.file.endsWith("/ChatSurface.vue")),
    "the chat renders for every user",
  );
  const gate = header.find((injection) => injection.file === "@@/components/AssistantGate.vue");
  assert.deepEqual((gate?.meta as { modes?: unknown })?.modes, [{ name: "claude-sonnet-5" }]);
  const head = admin.config.customization.customHeadItems ?? [];
  assert.ok(
    head.some((item) => item.innerCode === "html,body{background:#0E1318}"),
    "the console's own head items stay",
  );
  for (const item of head) assert.equal(item.attributes.src, undefined, JSON.stringify(item));
});

test("the chat page gets our markup profile and no charts, and the model is told to give figures as a table", async () => {
  const { admin } = await consoleWithAssistant();
  const agent = admin.activatedPlugins.find((plugin) => plugin.constructor.name === "AdminForthAgentPlugin");
  assert.equal((agent as unknown as { options: { systemPrompt?: string } }).options.systemPrompt, SYSTEM_PROMPT);
  assert.match(SYSTEM_PROMPT, /draws no charts: give figures as a markdown table, even when asked for a chart/);
  // What the chat renders by: the meta AssistantGate passes on, which the bundle bakes in.
  const gate = admin.config.customization.globalInjections.header.find(
    (injection) => injection.file === "@@/components/AssistantGate.vue",
  );
  assert.equal(CHAT_CHARTS, false);
  assert.deepEqual((gate?.meta as { markdown?: unknown })?.markdown, {
    charts: false,
    forbidTags: CHAT_SANITIZE.forbidTags,
    forbidAttributes: CHAT_SANITIZE.forbidAttributes,
    allowedUrlPattern: { source: CHAT_SANITIZE.allowedUrlPattern.source, flags: "" },
  });
  for (const tag of ["style", "form", "input", "button", "img", "video", "feImage", "pattern", "mglyph"]) {
    assert.ok(CHAT_SANITIZE.forbidTags.includes(tag), tag);
  }
  for (const attribute of ["style", "class", "background", "hidden", "popover", "srcset", "formaction"]) {
    assert.ok(CHAT_SANITIZE.forbidAttributes.includes(attribute), attribute);
  }
});

test("an answer takes at most the model calls the docs state, set here and not left to the plugin's default", async () => {
  const { admin } = await consoleWithAssistant();
  const agent = admin.activatedPlugins.find((plugin) => plugin.constructor.name === "AdminForthAgentPlugin");
  const options = (agent as unknown as { options: { maxModelCallsPerTurn?: number } }).options;
  assert.equal(options.maxModelCallsPerTurn, MAX_MODEL_CALLS);
  for (const page of ["run/access.md", "connect/optional-services.md"]) {
    const text = readFileSync(new URL(`../../docs-site/operate/${page}`, import.meta.url), "utf8");
    assert.ok(text.includes(`at most ${MAX_MODEL_CALLS} model calls`), `${page} states another figure`);
  }
});

// As the chat applies the pattern: a fragment alone stays; anything else is resolved against the page, must stay on
// its origin, and its path, query and fragment must match.
const PAGE = new URL("https://console.example/admin/overview");
function keepsLink(href: string): boolean {
  if (href.startsWith("#")) return true;
  const url = new URL(href, PAGE);
  return url.origin === PAGE.origin && CHAT_SANITIZE.allowedUrlPattern.test(url.pathname + url.search + url.hash);
}

test("an answer links only to console pages, with no query but Receive's coin and network ids", () => {
  const coin = "9b1c0de5-3f7a-4e2b-8c6d-1a2b3c4d5e6f",
    network = "6E0B6D56-AADA-4742-9834-E30FA25E13CE";
  for (const href of [
    "/admin/resource/withdrawals/show/a1",
    "/admin/resource/withdrawals/show/a1#attempts",
    "#history",
    `/admin/receive?coin=${coin}`,
    `/admin/receive?network=${network}`,
    `/admin/receive?coin=${coin}&network=${network}`,
  ]) {
    assert.ok(keepsLink(href), href);
  }
  // A query can open a create form prefilled by whoever wrote the text the model read.
  const prefilled = `/admin/resource/admin_users/create?values=${Buffer.from('{"role":"security_admin"}').toString("base64")}`;
  for (const href of [
    "https://attacker.invalid/p",
    "//attacker.invalid/p",
    "/\\attacker.invalid/p",
    "/\t/attacker.invalid/p",
    "javascript:alert(1)",
    "data:text/html,x",
    "mailto:a@b.c",
    prefilled,
    "/admin/resource/withdrawals?filter__status__eq=x",
    `/admin/receive?coin=${coin}&values=e30`,
    `/admin/receive?values=e30&coin=${coin}`,
    "/admin/receive?coin=USDT",
    `/admin/receive?network=${network}&coin=${coin}`,
    `/admin/receive?coin=${coin}#x`,
    `/admin/receive/?coin=${coin}`,
    `/admin/resource/admin_users/create?coin=${coin}`,
    `/admin/resource/withdrawals/create?network=${network}`,
  ]) {
    assert.ok(!keepsLink(href), href);
  }
});

test("with a key the chat stays out of the entry bundle, and zod is jitless before any of it loads", async () => {
  const { admin } = await consoleWithAssistant();
  const agent = admin.activatedPlugins.find((plugin) => plugin.constructor.name === "AdminForthAgentPlugin")!;
  const chat = `@@/plugins/${agent.constructor.name}/ChatSurface.vue`;
  // The entry imports every registered component, so a registered chat would load for every page and role.
  assert.ok(!Object.hasOwn(admin.codeInjector.allComponentNames, chat), "every page imports the chat");
  assert.ok(Object.values(admin.codeInjector.srcFoldersToSync).includes(`./plugins/${agent.constructor.name}/`));
  const head = admin.config.customization.customHeadItems ?? [];
  assert.deepEqual(
    head.filter((item) => item.innerCode?.includes("__zod_globalConfig")),
    [ZOD_JITLESS],
  );
  assert.deepEqual(ZOD_JITLESS, {
    tagName: "script",
    attributes: {},
    innerCode: "globalThis.__zod_globalConfig={jitless:true}",
  });
});

test("after serve the agent sees exactly the allowlisted tools, each behind the turn marker", async () => {
  const { admin } = await consoleWithAssistant();
  // The registry the console's own routes and an AI client's connection read is whole.
  const exposed = new AdminForthApiTools(
    admin,
    new McpResourceVisibility(admin),
    { default: 10, max: 100 },
    15_000,
    undefined,
  )
    .list(false)
    .map((tool) => tool.name);
  for (const writer of ["create_record", "update_record", "delete_record", "get_resources_list"]) {
    assert.ok(exposed.includes(writer), `the registry no longer offers ${writer}; this test proves nothing`);
  }
  // The tools a turn gets, through the agent's own connection: fetch_skill is the MCP plugin's and reads only skill
  // files; no step-up confirmation tool (src/mcp.ts).
  const connection = await connectMcp(admin.getPluginByClassName("AdminForthMcpPlugin") as never, {
    adminUser: user([WILDCARD]) as never,
    sessionId: SESSION,
    requestUrl: admin.config.baseUrlSlashed,
    adminPublicOrigin: "http://console.invalid",
  });
  try {
    assert.deepEqual(connection.tools.map((tool) => tool.name).sort(), [...ASSISTANT_TOOLS, "fetch_skill"].sort());
    assert.match(await connection.callTool("get_resource_data", { resourceId: "withdrawals" }), new RegExp(NOT_A_TURN));
    assert.match(await connection.callTool("create_record", { resourceId: "coins", record: {} }), /Unknown tool/);
  } finally {
    await connection.close();
  }
});

test("a turn's own tools leave out navigation: the model cannot open a page, a prefilled create form included", async () => {
  const { admin } = await consoleWithAssistant();
  // The provider every turn opens (agentRuntime.js), over the console's own in-process MCP plugin.
  const tools = await new AgentToolProvider(() => admin as never).open({
    adminUser: user([WILDCARD]) as never,
    sessionId: SESSION,
    adminPublicOrigin: "http://console.invalid",
  });
  try {
    assert.deepEqual(tools.baseTools.map((tool) => tool.name).sort(), [...AGENT_BASE_TOOLS].sort());
  } finally {
    await tools.close();
  }
  assert.ok(!AGENT_BASE_TOOLS.includes("navigate_user"));
  // An allowlist: a tool a later plugin version adds stays out until named.
  const offered = { instructions: "", dynamicTools: {}, approvalToolNames: [], close: async () => {} };
  const names = (baseTools: { name: string }[]) =>
    withAllowedBaseTools({ ...offered, baseTools } as never).baseTools.map((tool) => tool.name);
  assert.deepEqual(names([{ name: "get_resource" }, { name: "navigate_user" }, { name: "open_url" }]), [
    "get_resource",
  ]);
});

// append-steer-to-turn stores a steer's text in its turn for the transcript, bounded; the steer itself is the question.
const NO_MODEL_ROUTES = [
  "get-placeholder-messages",
  "attachment-upload-url",
  "get-sessions",
  "get-session-info",
  "create-session",
  "delete-session",
  "rename-session",
  "add-system-message-to-turns",
  "append-steer-to-turn",
];

type AgentEndpoint = { path: string; handler: (input: unknown) => Promise<unknown> };
async function agentEndpoints() {
  const { admin } = await consoleWithAssistant();
  const agent = admin.activatedPlugins.find((plugin) => plugin.constructor.name === "AdminForthAgentPlugin")!;
  const endpoints = new Map<string, AgentEndpoint>();
  agent.setupEndpoints({ endpoint: (options: AgentEndpoint) => endpoints.set(options.path, options) } as never);
  return {
    admin,
    agent: agent as unknown as { steerBuffer: { size(id: string): number; clear(id: string): void } },
    endpoints,
  };
}

test("every agent route is a counted, audited question or one that never sends text to the model", async () => {
  const { endpoints } = await agentEndpoints();
  assert.deepEqual(
    [...endpoints.keys()].sort(),
    [...QUESTION_ROUTES, ...NO_MODEL_ROUTES].map((name) => `/agent/${name}`).sort(),
  );
  const { hook, rows } = harness();
  for (const name of QUESTION_ROUTES) {
    await hook({
      adminUser: user([WILDCARD]),
      extra: { requestUrl: `${AGENT}/${name}`, body: { sessionId: SESSION } },
    });
  }
  assert.equal(rows.length, QUESTION_ROUTES.length);
});

test("a steer into a conversation that is not the asker's answers 403 and reaches no turn; the asker's own goes through", async (t) => {
  const { admin, agent, endpoints } = await agentEndpoints();
  const asker = user([ASSISTANT_KEY]);
  const own = "0f1e2d3c-4b5a-4968-8776-655443322110";
  const missing = "11111111-2222-4333-8444-555555555555";
  const sessions: Record<string, Record<string, unknown>> = {
    [SESSION]: { id: SESSION, asker_id: "a0b1c2d3-0000-4000-8000-000000000002" },
    [own]: { id: own, asker_id: asker.pk },
  };
  t.mock.method(admin, "resource", () => ({
    get: async ([filter]: { value: string }[]) => sessions[filter.value] ?? null,
  }));
  const steer = endpoints.get("/agent/steer")!;
  for (const sessionId of [SESSION, missing]) {
    const reply = response();
    assert.deepEqual(await steer.handler({ body: { sessionId, message: "x" }, adminUser: asker, response: reply }), {
      error: "No conversation of yours has this id.",
    });
    assert.equal(reply.status, 403);
    assert.equal(agent.steerBuffer.size(sessionId), 0, "the steer reached the conversation");
  }
  const reply = response();
  const accepted = (await steer.handler({
    body: { sessionId: own, message: "only BTC" },
    adminUser: asker,
    response: reply,
  })) as {
    ok?: boolean;
    queued?: number;
  };
  t.after(() => agent.steerBuffer.clear(own));
  assert.deepEqual([reply.status, accepted.ok, accepted.queued], [200, true, 1]);
});

test("an appended steer stops at what one request may carry, and only the asker's own conversation is measured", async (t) => {
  const { admin, endpoints } = await agentEndpoints();
  const asker = user([ASSISTANT_KEY]);
  const own = "0f1e2d3c-4b5a-4968-8776-655443322110";
  const sessions: Record<string, Record<string, unknown>> = {
    [SESSION]: { id: SESSION, asker_id: "a0b1c2d3-0000-4000-8000-000000000002" },
    [own]: { id: own, asker_id: asker.pk },
  };
  // The asker's newest turn is a system note, which the plugin skips; the other conversation's turn is already full.
  const turns = [
    { id: "note", session_id: own, prompt: "__adminforth_system_message__", created_at: "2026-12-17T10:02:00Z" },
    { id: "asked", session_id: own, prompt: "why?", created_at: "2026-12-17T10:01:00Z" },
    { id: "full", session_id: SESSION, prompt: "x".repeat(TURN_PROMPT_BYTES), created_at: "2026-12-17T10:00:00Z" },
  ];
  t.mock.method(admin, "resource", (id: string) =>
    id === "agent_sessions"
      ? { get: async ([filter]: { value: string }[]) => sessions[filter.value] ?? null }
      : {
          list: async ([filter]: { value: string }[]) =>
            turns
              .filter((turn) => turn.session_id === filter.value)
              .sort((a, b) => b.created_at.localeCompare(a.created_at))
              .map((turn) => ({ ...turn })),
          update: async (turnId: string, fields: Record<string, string>) =>
            Object.assign(
              turns.find((turn) => turn.id === turnId)!,
              fields,
            ),
        },
  );
  const append = endpoints.get("/agent/append-steer-to-turn")!;
  const send = async (sessionId: string, message: string) => {
    const reply = response();
    const answer = await append.handler({ body: { sessionId, message }, adminUser: asker, response: reply });
    return [reply.status, answer];
  };
  const prompt = (turnId: string) => turns.find((turn) => turn.id === turnId)!.prompt;
  const steer = "s".repeat(60 * 1024);

  assert.deepEqual(await send(own, steer), [200, { ok: true }]);
  const stored = prompt("asked");
  assert.ok(stored.startsWith("why?") && stored.endsWith(steer), "the first steer did not reach its turn");
  assert.deepEqual(await send(own, steer), [413, { error: "This question holds as much text as it may." }]);
  assert.equal(prompt("asked"), stored, "a refused steer reached the turn");
  assert.ok(Buffer.byteLength(stored) <= TURN_PROMPT_BYTES);
  // Another person's conversation, or none, answers alike: no size answer measures it.
  for (const sessionId of [SESSION, "11111111-2222-4333-8444-555555555555"]) {
    assert.deepEqual(await send(sessionId, "s"), [403, { error: "No conversation of yours has this id." }], sessionId);
  }
  assert.equal(prompt("full").length, TURN_PROMPT_BYTES);
  // The bound the access page states.
  const page = readFileSync(new URL("../../docs-site/operate/run/access.md", import.meta.url), "utf8");
  assert.ok(page.includes(`keep at most ${TURN_PROMPT_BYTES / 1024} KiB of text`), "access.md states another bound");
});

test("the gate runs last, after the permission hook, on the real console", async () => {
  const { admin } = await consoleWithAssistant();
  const hooks = admin.config.auth?.adminUserAuthorize as unknown as Array<
    (context: unknown) => Promise<{ allowed?: boolean }>
  >;
  assert.ok(hooks.length >= 2);
  const refused = await hooks.at(-1)!({
    adminUser: user(["withdrawals:list"]),
    extra: { requestUrl: `${AGENT}/get-sessions` },
  });
  assert.equal(refused.allowed, false);
});

test("the door is high-risk and reached through * alone; no seeded role reads the transcripts", async () => {
  const { admin, CONSOLE_CATALOG_INPUT } = await consoleWithAssistant();
  assert.equal(ASSISTANT_KEY, "custom:assistant.use");
  assert.equal(ASSISTANT_DOOR, ASSISTANT_KEY);
  assert.equal(DOORS.find((door) => door.door === "assistant.use")?.risk, "high");
  const keys = catalogKeys(CONSOLE_CATALOG_INPUT);
  for (const key of [
    ASSISTANT_KEY,
    "agent_sessions:list",
    "agent_sessions:show",
    "agent_turns:list",
    "agent_turns:show",
  ]) {
    assert.ok(keys.has(key), key);
  }
  for (const key of [
    "agent_turns:create",
    "agent_turns:edit",
    "agent_turns:delete",
    "agent_turns:filter",
    "agent_sessions:edit",
  ]) {
    assert.ok(!keys.has(key), key);
  }
  for (const role of seedRoleGrants(CONSOLE_CATALOG_INPUT)) {
    for (const key of role.permissions) {
      assert.ok(key !== ASSISTANT_KEY && !/^agent_(sessions|turns):/.test(key), `${role.name} holds ${key}`);
    }
  }
  const flat = (items: readonly { resourceId?: string; children?: unknown[] }[]): { resourceId?: string }[] =>
    items.flatMap((item) => [item, ...flat((item.children ?? []) as never)]);
  assert.ok(
    !flat(admin.config.menu).some((item) => item.resourceId?.startsWith("agent_")),
    "the transcripts got a menu entry",
  );
});
