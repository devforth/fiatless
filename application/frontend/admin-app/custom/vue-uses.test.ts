import assert from "node:assert/strict";
import test from "node:test";

import "./standin/mount.js";

const { default: addCustomUses } = await import("./vue-uses.js");

function routerAt(path: string) {
  const calls: string[] = [];
  const routes: { path: string; redirect: (to: object) => object }[] = [];
  const guards: ((to: object) => unknown)[] = [];
  const router = {
    addRoute: (route: (typeof routes)[number]) => void routes.push(route),
    getRoutes: () => [],
    beforeEach: (guard: (typeof guards)[number]) => void guards.push(guard),
    resolve: () => ({}),
    back: () => void calls.push("back"),
    replace: (location: { path: string }) => calls.push(`replace ${location.path}`),
    currentRoute: { value: { path } },
  };
  addCustomUses({ config: { globalProperties: { $router: router } } } as never);
  /** Where the guards send a visit, undefined when it goes on. */
  const sentTo = (to: object) => guards.map((guard) => guard(to)).find((place) => place !== undefined);
  return { router, calls, routes, sentTo };
}

test("a link fills no field of a create form", () => {
  const { sentTo } = routerAt("/");
  const create = (query: object) => ({
    name: "resource-create",
    path: "/resource/admin_users/create",
    query,
    hash: "",
  });
  const blank = { path: "/resource/admin_users/create", query: { returnTo: "/rates" }, hash: "", replace: true };
  assert.deepEqual(sentTo(create({ values: "e30=", readonlyColumns: "W10=", returnTo: "/rates" })), blank);
  assert.deepEqual(sentTo(create({ readonlyColumns: "W10=", returnTo: "/rates" })), blank);
  assert.equal(sentTo(create({ returnTo: "/rates" })), undefined);
  assert.equal(sentTo({ name: "receive", path: "/receive", query: { values: "e30=" }, hash: "" }), undefined);
});

// The assistant's plugin pushes the link's whole path (TextRenderer.vue), so /admin/receive opened /admin/admin/receive.
test("a console link with the base in it opens its page, its query and hash kept", () => {
  const { routes } = routerAt("/");
  assert.deepEqual(
    routes.map((route) => route.path),
    ["/admin/:rest(.*)*"],
  );
  const opened = (path: string) => routes[0].redirect({ path, query: { coin: "c-1" }, hash: "#x" });
  assert.deepEqual(opened("/admin/receive"), { path: "/receive", query: { coin: "c-1" }, hash: "#x" });
  assert.deepEqual(opened("/admin"), { path: "/", query: { coin: "c-1" }, hash: "#x" });
});

test("Back from a deep link opens the page's list, and goes back inside the console", () => {
  window.history.replaceState({ back: null }, "");
  const refused = routerAt("/resource/admin_roles/show/operator");
  refused.router.back();
  assert.deepEqual(refused.calls, ["replace /resource/admin_roles"]);
  const page = routerAt("/rates");
  page.router.back();
  assert.deepEqual(page.calls, ["replace /"]);

  window.history.replaceState({ back: "/resource/admin_roles" }, "");
  const inside = routerAt("/resource/admin_roles/edit/operator");
  inside.router.back();
  assert.deepEqual(inside.calls, ["back"]);
});
