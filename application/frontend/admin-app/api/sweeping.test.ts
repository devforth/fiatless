import assert from "node:assert/strict";
import test from "node:test";

import sweepingSessionsResource from "../resources/sweeping_sessions.js";
import { initSweepingApi } from "./sweeping.js";

test("legacy sweeping API registers no start or options endpoint", () => {
  const endpoints: Array<{ method: string; path: string }> = [];
  let resourceCalls = 0;
  const admin = {
    express: {
      endpoint(endpoint: { method: string; path: string }) {
        endpoints.push(endpoint);
      },
    },
    resource() {
      resourceCalls += 1;
      throw new Error("contained sweeping API must not read resources");
    },
  };

  initSweepingApi(admin as never);

  assert.deepEqual(endpoints, []);
  assert.equal(resourceCalls, 0);
});

test("sweeping sessions remain read-only without a start-sweep action", () => {
  const resource = sweepingSessionsResource as any;

  assert.deepEqual(resource.options.allowedActions, {
    edit: false,
    delete: false,
    create: false,
  });
  assert.equal(resource.options.pageInjections.list, undefined);
  assert.equal(
    resource.options.pageInjections.show.bottom,
    "@@/SweepingSessionFlow.vue",
  );
});
