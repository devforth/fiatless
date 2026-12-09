import assert from "node:assert/strict";
import test from "node:test";
import { refusalOf } from "../../src/api/publicApi.js";
import { ConsoleError, SLOW_TIMEOUT_MS, TIMEOUT_MS, consoleGet, consolePost, consoleReply } from "./api.js";

type Asked = { url: string; init: RequestInit };

function backend(
  t: { mock: { method: typeof test.mock.method } },
  answer: (asked: Asked) => Response | Promise<Response>,
) {
  const asked: Asked[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, init: RequestInit) => {
    asked.push({ url, init });
    return answer({ url, init });
  });
  return asked;
}

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });

// CONSOLE-11: one base under the cookie's path, never cached, a deadline on every call.
test("every call goes under /admin/api, uncached, with a deadline, and a POST sends JSON", async (t) => {
  const asked = backend(t, () => json(200, { ok: true }));
  assert.deepEqual(await consoleGet("/networks/status"), { ok: true });
  assert.deepEqual(await consolePost("/treasury/counts", { reason: "r" }), { ok: true });
  assert.deepEqual(
    asked.map(({ url, init }) => [url, init.method, init.cache, init.body ?? null]),
    [
      ["/admin/api/networks/status", "GET", "no-store", null],
      ["/admin/api/treasury/counts", "POST", "no-store", JSON.stringify({ reason: "r" })],
    ],
  );
  assert.equal(new Headers(asked[1].init.headers).get("Content-Type"), "application/json");
  assert.ok(
    asked.every(({ init }) => init.signal instanceof AbortSignal),
    "a call without a deadline can hang",
  );
  assert.ok(
    TIMEOUT_MS > 30_000 && SLOW_TIMEOUT_MS > 120_000,
    "the browser gives up before the console's own call to the backend",
  );
});

// The W1 adapter's refusals (src/api/publicApi.ts refusalOf) and the console's own sentences read the same way here.
test("a refusal is one ConsoleError: the status, the backend's code, its words, and the body", async (t) => {
  let next = json(
    409,
    refusalOf("countTreasury", 409, {
      error: { code: "count_not_settled", message: "Not settled yet", not_settled_reason: "evaluating" },
    }),
  );
  backend(t, () => next);
  const refused = await consolePost("/treasury/counts").then(
    () => null,
    (error: unknown) => error,
  );
  assert.ok(refused instanceof ConsoleError);
  assert.deepEqual(
    [refused.status, refused.code, refused.message],
    [409, "count_not_settled", "Not settled yet (count_not_settled)"],
  );
  assert.deepEqual((refused.body as { error: { rule?: string } }).error.rule, "evaluating");

  next = json(403, { error: "Your role does not hold custom:treasury.count" });
  await assert.rejects(consoleGet("/treasury"), {
    status: 403,
    code: null,
    message: "Your role does not hold custom:treasury.count",
  });
  next = json(502, refusalOf("listRates", 502, null));
  await assert.rejects(consoleGet("/rates"), { status: 502, message: "The backend answered 502" });
  next = new Response("bad gateway", { status: 502 });
  await assert.rejects(consoleGet("/rates"), { status: 502, message: "The request failed with status 502" });
  // consoleReply hands a refusal back for a page that words each status itself.
  next = json(422, { error: { code: "asset_unavailable", message: "asset is not enabled" } });
  assert.deepEqual(await consoleReply("POST", "/withdrawals", {}), {
    ok: false,
    status: 422,
    body: { error: { code: "asset_unavailable", message: "asset is not enabled" } },
  });
});

test("nothing answering is a ConsoleError of status 0; a page's own abort stays its own", async (t) => {
  let fail: (init: RequestInit) => Promise<Response> = async () => {
    throw new TypeError("Failed to fetch");
  };
  backend(t, ({ init }) => fail(init));
  await assert.rejects(consoleGet("/rates"), { status: 0, message: "The console could not be reached." });
  fail = (init) =>
    new Promise((_resolve, reject) => init.signal!.addEventListener("abort", () => reject(init.signal!.reason)));
  await assert.rejects(consoleGet("/rates", { timeoutMs: 10 }), {
    status: 0,
    message: "The console did not answer in time.",
  });
  const page = new AbortController();
  const asked = consoleGet("/rates", { signal: page.signal });
  page.abort();
  await assert.rejects(
    asked,
    (error: unknown) => !(error instanceof ConsoleError) && (error as Error).name === "AbortError",
  );
});

// Home read a cut body as a null success, threw on it inside its refresh and never refreshed again.
test("a success cut mid-body or not JSON is no answer, never a null body", async (t) => {
  // The headers come at once; the body stops halfway until the call's signal ends it.
  let answer = (init: RequestInit) =>
    new Response(
      new ReadableStream({
        start(body) {
          body.enqueue(new TextEncoder().encode('{"networks": ['));
          init.signal!.addEventListener("abort", () => body.error(init.signal!.reason));
        },
      }),
      { status: 200 },
    );
  backend(t, ({ init }) => answer(init));
  const page = new AbortController();
  const asked = consoleGet("/treasury-bindings", { signal: page.signal });
  await new Promise((resolve) => setTimeout(resolve, 5));
  page.abort();
  await assert.rejects(
    asked,
    (error: unknown) => !(error instanceof ConsoleError) && (error as Error).name === "AbortError",
  );
  await assert.rejects(consoleGet("/treasury-bindings", { timeoutMs: 20 }), {
    status: 0,
    message: "The console did not answer in time.",
  });
  answer = () => new Response("<html>a proxy's page</html>", { status: 200 });
  await assert.rejects(consoleReply("GET", "/treasury-bindings"), {
    status: 200,
    message: "The console's answer could not be read.",
  });
});
