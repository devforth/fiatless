import assert from "node:assert/strict";
import { readFile, readdir } from "node:fs/promises";
import test from "node:test";
import { useBackend } from "./fiatless.js";
import type { RouteHandler } from "./route.js";

const ID = "b5b50000-0000-4000-8000-000000000001";
// Any id a route names, and any query parameter it reads, as a uuid.
const anyName = () => new Proxy({}, { get: (_, name) => (typeof name === "string" ? ID : undefined) });

// A link, an image or a chart in an assistant answer makes the viewer's browser send a GET, with its session and any
// query, and no click. So every console GET reads only, called with every key, any id and any query.
test("every console GET writes nothing: no audit row, no statement but a read, no backend call but a GET", async (t) => {
  const { initConsoleApi } = await import("./routes.js");
  const gets: { path: string; handler: RouteHandler }[] = [];
  const app = { get: (path: string, handler: RouteHandler) => gets.push({ path, handler }), post: () => {} };
  const writes: string[] = [];
  const statements: string[] = [];
  const write = (what: string) => async () => {
    writes.push(what);
    return { ok: true };
  };
  const admin = {
    express: { authorize: (handler: RouteHandler) => handler },
    resource: (id: string) => ({
      create: write(`create ${id}`),
      update: write(`update ${id}`),
      delete: write(`delete ${id}`),
      get: async () => null,
      list: async () => [],
      count: async () => 0,
      dataConnector: {
        client: {
          query: async (sql: string) => {
            statements.push(sql);
            return { rows: [] };
          },
        },
      },
    }),
  };
  initConsoleApi(app as never, admin as never, "testnet");

  // Every GET a module registers, so a route added later is walked too.
  const sources = (await readdir(new URL("./", import.meta.url))).filter(
    (name) => name.endsWith(".ts") && !name.endsWith(".test.ts"),
  );
  let declared = 0;
  for (const name of sources) {
    declared += (await readFile(new URL(name, import.meta.url), "utf8")).match(/\bmethod: "get",/g)?.length ?? 0;
  }
  assert.ok(gets.length >= 40, `only ${gets.length} GET routes were started`);
  assert.equal(gets.length, declared, "a GET was registered apart from the modules' route() calls");

  const backend: string[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init?: RequestInit) => {
    backend.push(`${init?.method ?? "GET"} ${url}`);
    return Response.json({ data: [], next_cursor: null });
  });
  t.mock.method(console, "error", () => {});
  useBackend({ url: "http://api.internal:8080", key: "console-service-key" });
  t.after(() => useBackend(null));
  const refused: string[] = [];
  for (const { path, handler } of gets) {
    for (const query of [{}, anyName()]) {
      let status = 200;
      const res = {
        status(code: number) {
          status = code;
          return res;
        },
        json: () => res,
        send: () => res,
        end: () => res,
        type: () => res,
        sendFile: () => res,
        setHeader: () => res,
      };
      const adminUser = {
        pk: ID,
        dbUser: { id: ID, email: "probe@example.com", role: "security_admin" },
        permissions: ["*"],
      };
      await handler(
        { adminUser, params: anyName(), query, body: {}, headers: {}, get: () => undefined } as never,
        res as never,
      );
      if (status === 403) refused.push(path);
    }
  }
  assert.deepEqual(refused, [], "a GET refused the wildcard, so it was never walked");
  assert.ok(statements.length > 0 && backend.length > 0, "no GET reached the database or the backend");
  assert.deepEqual(writes, []);
  const reads = /^\s*(?:SELECT|WITH)\b/i;
  const changes = /\b(?:INSERT|UPDATE|DELETE|MERGE|TRUNCATE|CALL|COPY|LOCK|NOTIFY|nextval|setval|set_config)\b/i;
  assert.deepEqual(
    statements.filter((sql) => !reads.test(sql) || changes.test(sql)),
    [],
  );
  assert.deepEqual(
    backend.filter((call) => !call.startsWith("GET ")),
    [],
  );
});
