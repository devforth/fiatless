import test from "node:test";
import assert from "node:assert/strict";
import { mountPage } from "../standin/mount.js";

// Its own process (one per test file): the console is imported once, as the image starts it with its release.
process.env.FIATLESS_VERSION = "v9.9.9-test";

test("the sidebar names the release the image was built from", async () => {
  const { admin } = await import("../../src/index.js");
  const sidebar = (admin.config.customization.globalInjections?.sidebar ?? []) as {
    file?: string;
    meta?: { version?: string };
  }[];
  assert.deepEqual(
    sidebar.map((injection) => [injection.file, injection.meta?.version]),
    [["@@/components/ConsoleVersion.vue", "v9.9.9-test"]],
  );
});

test("the release reaches no one before sign-in", async () => {
  const { admin } = await import("../../src/index.js");
  type Endpoint = { path: string; handler: (input: unknown) => Promise<unknown> };
  const endpoints = new Map<string, Endpoint>();
  (admin as unknown as { restApi: { registerEndpoints(server: unknown): void } }).restApi.registerEndpoints({
    endpoint: (endpoint: Endpoint) => endpoints.set(endpoint.path, endpoint),
    // @adminforth/mcp's OAuth discovery and token routes sit on the app itself.
    expressApp: { get() {}, post() {} },
  });
  const reply = await endpoints.get("/get_config")!.handler({
    body: {},
    query: {},
    headers: {},
    cookies: [],
    requestUrl: "/admin/adminapi/v1/get_config",
    tr: (text: string) => text,
    response: { setHeader() {} },
  });
  assert.equal((reply as { loggedIn?: boolean }).loggedIn, false, "premise: the call carries no session");
  assert.ok(!JSON.stringify(reply).includes("v9.9.9-test"), "the sign-in page's config names the release");
});

test("the sidebar's line says dev for a build no release named, never nothing", async () => {
  for (const [meta, shown] of [
    [{ version: "v1.2.3" }, "Fiatless v1.2.3"],
    [{ version: "" }, "Fiatless dev"],
    [undefined, "Fiatless dev"],
  ] as const) {
    const line = await mountPage("components/ConsoleVersion.vue", { keys: [], props: { meta } });
    assert.equal(line.text(), shown);
  }
});
