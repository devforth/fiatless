import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { readModesOf } from "./readModes.js";

// Home's money refresh as Overview.vue writes it, run with stand-in refs: a success callback that throws (a read that
// answered null) fails that refresh only, and the next change still reads.
test("a refresh whose success callback throws leaves Home refreshing", async () => {
  const page = readFileSync(new URL("./Overview.vue", import.meta.url), "utf8");
  const source = page.slice(page.indexOf("async function refresh()"), page.indexOf("// Latest on its own"));
  assert.ok(source.startsWith("async function refresh()"), "Overview.vue no longer holds refresh()");
  const ref = <T>(value: T) => ({ value });
  const refs = {
    loading: ref(false), canBalances: ref(false), canPayouts: ref(true), payouts: ref<unknown[]>([]), approval: ref(null),
    shortfalls: ref(null), canTopUp: ref(false), attentionError: ref(""), now: ref(0), balanceError: ref(""), rows: ref([]),
    incidents: ref([]), incidentError: ref(""), bindings: ref([]), bindingError: ref(""), setAside: ref([]),
    setAsideError: ref(""), readModes: ref<unknown[]>([]),
  };
  let answer: unknown = null;
  const reads: string[] = [];
  const readJSON = () => async (path: string) => {
    reads.push(path);
    return answer;
  };
  const refresh = new Function(...Object.keys(refs), "readJSON", "readBalances", "readModesOf",
    `let again = false; let request;\n${source}\nreturn refresh;`)(...Object.values(refs), readJSON, async () => {}, readModesOf) as
    () => Promise<void>;

  await assert.rejects(refresh(), TypeError);
  assert.equal(refs.loading.value, false, "a throwing success callback left loading set");
  const cheap = { blockchain_id: "tron", credits_per_second: 500, reason: "per_second_limit", check_requested_at: null };
  answer = { withdrawals: [{ id: "payout" }], read_modes: [cheap, { blockchain_id: "malformed" }] };
  await refresh();
  assert.deepEqual([reads, refs.payouts.value], [["/overview/attention", "/overview/attention"], [{ id: "payout" }]],
    "the next refresh did not read");
  assert.deepEqual(refs.readModes.value, [cheap], "Home did not keep the networks read cheaply for Needs attention");
});
