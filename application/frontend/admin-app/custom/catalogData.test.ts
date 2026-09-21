import assert from "node:assert/strict";
import test from "node:test";
import { catalogResource, runtimeCatalog } from "./catalogData.js";

test("registry and runtime catalogs follow their actual pagination envelopes and enforce grants", async () => {
  const user = { permissions: ["coins:list", "custom:reference.read"] };
  const offsets: unknown[] = [];
  const api = async ({ body }: { body: Record<string, unknown> }) => {
    offsets.push(body.offset);
    return { data: Array.from({ length: body.offset === 0 ? 100 : 1 }, (_, index) => ({ id: Number(body.offset) + index })), total: 101 };
  };
  assert.equal((await catalogResource(api, user, "coins", "name")).length, 101);
  assert.deepEqual(offsets, [0, 100]);
  await assert.rejects(catalogResource(api, { permissions: [] }, "coins", "name"), /cannot read/);
  assert.deepEqual(offsets, [0, 100]);

  const original = globalThis.fetch;
  const urls: string[] = [];
  globalThis.fetch = async (url) => {
    urls.push(String(url));
    return new Response(JSON.stringify({ data: [{ id: urls.length }], page: { has_more: urls.length === 1, next_cursor: urls.length === 1 ? "next/row" : null } }), { status: 200 });
  };
  try {
    assert.equal((await runtimeCatalog(user, "networks")).length, 2);
    assert.equal(new URL(urls[1], "https://console.example").searchParams.get("cursor"), "next/row");
    await assert.rejects(runtimeCatalog({ permissions: [] }, "networks"), /cannot read/);
    assert.equal(urls.length, 2);
  } finally { globalThis.fetch = original; }
});
