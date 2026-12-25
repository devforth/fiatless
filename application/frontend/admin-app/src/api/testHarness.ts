// How the API tests call the console's doors: routes are captured, not served, and one list holds every audit row, query
// and backend call in the order they were made. One the test gave no answer for fails the call that made it.
import assert from "node:assert/strict";
import type express from "express";
import type AdminForth from "adminforth";
import { CONSOLE_API_BASE, useBackend } from "./fiatless.js";
import type { RouteHandler } from "./route.js";

export type Row = Record<string, unknown>;
type Query = { resource: string; sql: string; params?: unknown[] };
type BackendCall = { method: string; url: URL; path: string; headers: Record<string, string>; body?: any };
type Event = { audit: Row } | { query: Query } | { backend: BackendCall };

export type Fakes = {
  /** What the audit trail answers a row: written, unless named. */
  audit?: { ok: boolean; error?: string };
  /** A statement's rows, or a throw as the database's own; undefined is a statement the test did not expect. */
  query?: (sql: string, params?: unknown[]) => Row[] | undefined;
  /** The backend's answer, or a throw as a lost connection; undefined is a call the test did not expect. */
  backend?: (call: BackendCall) => Response | undefined;
  /** A money door asks for a fresh second factor (stepUpDoors.test.ts): true takes the request as confirmed. */
  stepUp?: true;
};

const ACCOUNT = "9f6c1d20-0000-4000-8000-000000000001";

export const session = (permissions: readonly string[], role = "operator") => ({
  pk: ACCOUNT,
  dbUser: { id: ACCOUNT, email: "ops@example.com", role },
  permissions: [...permissions],
});

export function harness(register: (app: express.Application, admin: AdminForth) => void = () => {}, fakes: Fakes = {}) {
  const routes = new Map<string, RouteHandler>();
  const events: Event[] = [];
  const authorized = new Set<RouteHandler>();
  // A door may answer a failed read as a state, so call() names these too.
  const unexpected: string[] = [];
  const refuse = (what: string): never => {
    unexpected.push(what);
    throw new Error(what);
  };
  const add = (method: string) => (path: string, handler: RouteHandler) => {
    assert.ok(path.startsWith(`${CONSOLE_API_BASE}/`), `${path} is outside the session cookie's path`);
    assert.ok(authorized.has(handler), `${path} skips AdminForth's session check`);
    routes.set(`${method} ${path.slice(CONSOLE_API_BASE.length)}`, handler);
  };
  const app = { get: add("GET"), post: add("POST") } as unknown as express.Application;
  const admin = {
    express: { authorize: (handler: RouteHandler) => (authorized.add(handler), handler) },
    getPluginByClassName: () => ({ verify: async () => ({ ok: fakes.stepUp ?? refuse("a second-factor code") }) }),
    resource(id: string) {
      if (id === "audit_events") {
        return {
          async create(row: Row) {
            events.push({ audit: row });
            return fakes.audit ?? { ok: true };
          },
        };
      }
      // A door that only passes a request on asks for the trail alone.
      if (!fakes.query) return refuse(`the resource ${id}`);
      const query = async (sql: string, params?: unknown[]) => {
        events.push({ query: { resource: id, sql, params } });
        return { rows: fakes.query!(sql, params) ?? refuse(`the query ${sql}`) };
      };
      return { dataConnector: { client: { query } } };
    },
  } as unknown as AdminForth;
  register(app, admin);

  const backend = async (url: string, init: RequestInit = {}) => {
    const { method = "GET", headers, body } = init;
    const at = new URL(url);
    const made = {
      method,
      url: at,
      path: at.pathname + at.search,
      headers: headers as Record<string, string>,
      body: typeof body === "string" ? JSON.parse(body) : body,
    };
    events.push({ backend: made });
    return fakes.backend?.(made) ?? refuse(`the backend call ${method} ${url}`);
  };

  /** One request to a route, named as "POST /treasury/counts". */
  async function call(route: string, req: Row) {
    const handler = routes.get(route);
    assert.ok(handler, `no route ${route}`);
    const reply = { status: 200, body: undefined as any, headers: {} as Record<string, string> };
    const res = {
      status: (code: number) => ((reply.status = code), res),
      json: (body: unknown) => ((reply.body = body), res),
      setHeader: (name: string, value: string) => ((reply.headers[name] = value), res),
      // The backend's answer passed on as its bytes.
      send: (body: Buffer) => ((reply.body = JSON.parse(body.toString())), res),
      end: () => res,
    };
    const realFetch = globalThis.fetch;
    globalThis.fetch = backend as never;
    useBackend({ url: "http://localhost:8080", key: "console-service-key" });
    try {
      await handler({ query: {}, params: {}, body: {}, ...req } as never, res as never);
    } finally {
      globalThis.fetch = realFetch;
      useBackend(null);
    }
    assert.deepEqual(unexpected, [], `${route} asked for what the test did not expect`);
    return reply;
  }

  const all = <K extends string>(kind: K) => events.flatMap((event) => (kind in event ? [(event as any)[kind]] : []));
  return {
    app,
    admin,
    routes,
    /** What the test may turn between two calls. */
    fakes,
    events,
    call,
    get order() {
      return events.map((event) => Object.keys(event)[0]);
    },
    get audited(): Row[] {
      return all("audit");
    },
    get queries(): Query[] {
      return all("query");
    },
    get fetched(): BackendCall[] {
      return all("backend");
    },
  };
}

/** Runs what logs a failure the test makes on purpose. */
export async function quietly<T>(run: () => Promise<T>): Promise<T> {
  const realError = console.error;
  console.error = () => {};
  try {
    return await run();
  } finally {
    console.error = realError;
  }
}
