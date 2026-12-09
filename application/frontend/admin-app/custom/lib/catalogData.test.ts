import assert from "node:assert/strict";
import test from "node:test";
import { catalogResource, consoleCatalog } from "./catalogData.js";

test("the registry follows its pagination envelope, the console catalog is one read, and both enforce grants", async () => {
  const user = { permissions: ["coins:list", "custom:reference.read"] };
  const offsets: unknown[] = [];
  const api = async ({ body }: { body: Record<string, unknown> }) => {
    offsets.push(body.offset);
    return {
      data: Array.from({ length: body.offset === 0 ? 100 : 1 }, (_, index) => ({ id: Number(body.offset) + index })),
      total: 101,
    };
  };
  assert.equal((await catalogResource(api, user, "coins", "name")).length, 101);
  assert.deepEqual(offsets, [0, 100]);
  await assert.rejects(catalogResource(api, { permissions: [] }, "coins", "name"), /cannot read/);
  assert.deepEqual(offsets, [0, 100]);

  const original = globalThis.fetch;
  const urls: string[] = [];
  let answer: { status: number; body: unknown } = {
    status: 200,
    body: { networks: [{ id: "n" }], assets: [{ id: "a" }] },
  };
  globalThis.fetch = async (url) => {
    urls.push(String(url));
    return new Response(JSON.stringify(answer.body), { status: answer.status });
  };
  try {
    assert.deepEqual(await consoleCatalog(user), { networks: [{ id: "n" }], assets: [{ id: "a" }] });
    assert.deepEqual(urls, ["/admin/api/catalog"]);
    await assert.rejects(consoleCatalog({ permissions: [] }), /cannot read/);
    assert.equal(urls.length, 1, "a role without the key never asks");
    answer = { status: 503, body: { error: "Networks and assets are unavailable" } };
    await assert.rejects(consoleCatalog(user), /Networks and assets are unavailable/);
    answer = { status: 200, body: { data: [], next_cursor: null } };
    await assert.rejects(consoleCatalog(user), /Could not read the catalog/, "a merchant-API page is not the catalog");
  } finally {
    globalThis.fetch = original;
  }
});
