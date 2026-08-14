import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import test from "node:test";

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

// The `sweeping_sessions` and `sweeps` console screens are gone, along with the
// SweepingSessionFlow panel that replaced their show page.
//
// Nothing in Go references models.SweepingSession or models.Sweep — not a
// writer, not a reader, not a test — so both tables are permanently empty, and
// the flow panel drew every money field (amount, fee, tx_id, to_address) from
// `transactions`, which lost its last writer when the superseded ingestion
// generation was deleted. Repairing the panel instead of removing it would have
// produced a money-flow screen reporting 0 for every sweep: the same false
// capability, relocated from an API route to the console.
//
// This fails if any of the three come back.
test("the legacy sweeping console surface stays unregistered", () => {
  const resources = readdirSync(new URL("../resources/", import.meta.url));
  for (const gone of ["sweeping_sessions.ts", "sweeps.ts"]) {
    assert.ok(
      !resources.includes(gone),
      `resources/${gone} is a console screen over a table nothing writes`,
    );
  }

  const index = readFileSync(new URL("../index.ts", import.meta.url), "utf8");
  for (const gone of ["sweeping_sessions", "sweeps", "SweepingFlow"]) {
    assert.ok(
      !index.includes(gone),
      `index.ts still registers the removed sweeping surface: ${gone}`,
    );
  }

  // Positive half: the console still registers the canonical successor, so a
  // wholesale gutting of index.ts cannot satisfy the assertions above.
  assert.ok(index.includes("chain_transactions"));
});
