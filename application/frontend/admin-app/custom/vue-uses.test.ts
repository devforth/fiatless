import assert from "node:assert/strict";
import test from "node:test";

import "./standin/mount.js";

const { default: addCustomUses } = await import("./vue-uses.js");

function routerAt(path: string) {
  const calls: string[] = [];
  const router = {
    getRoutes: () => [],
    beforeEach: () => {},
    resolve: () => ({}),
    back: () => void calls.push("back"),
    replace: (location: { path: string }) => calls.push(`replace ${location.path}`),
    currentRoute: { value: { path } },
  };
  addCustomUses({ config: { globalProperties: { $router: router } } } as never);
  return { router, calls };
}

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
