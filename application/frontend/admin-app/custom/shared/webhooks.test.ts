import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  allowlistEntryError,
  choiceChanged,
  choiceOf,
  deliveriesQuery,
  deliveryMark,
  endpointUrlError,
  eventGroups,
  eventsOf,
  eventsWord,
  flipEvent,
  flipGroup,
  groupState,
  parseEndpointCommand,
  parseEventsCommand,
  parsePrivateAddressesCommand,
  privateAddressesRequest,
  registerEndpointRequest,
  sendsAgain,
  shownEntry,
  unencrypted,
} from "./webhooks.js";

// The generated catalog (TestDocsFactsMatchTheCode), as the console server reads it.
const CATALOG: string[] = JSON.parse(
  readFileSync(new URL("../../../../backend/api/facts.json", import.meta.url), "utf8"),
).webhook_event_types;

test("the picker groups every type of the generated catalog, and a type under a new word is never lost", () => {
  const groups = eventGroups(CATALOG);
  assert.deepEqual(
    groups.map((group) => group.label),
    ["Payments", "Payouts", "Addresses"],
  );
  assert.deepEqual(groups.flatMap((group) => group.types).sort(), [...CATALOG].sort());
  assert.ok(
    groups[0].types.every((type) => type.startsWith("transaction.")) &&
      groups[1].types.every((type) => type.startsWith("payout.")),
  );
  assert.deepEqual(eventGroups(["refund.issued", "payout.failed"]), [
    { label: "Payouts", types: ["payout.failed"] },
    { label: "Other", types: ["refund.issued"] },
  ]);
});

test("All events is null, a choice keeps the catalog's order, and an empty one is refused", () => {
  assert.deepEqual(eventsOf(choiceOf(null), CATALOG), { ok: true, events: null });
  assert.deepEqual(eventsOf({ all: false, picks: ["payout.failed", "transaction.confirmed"] }, CATALOG), {
    ok: true,
    events: ["transaction.confirmed", "payout.failed"],
  });
  assert.deepEqual(eventsOf({ all: false, picks: [] }, CATALOG), { ok: false, error: "Choose an event" });
  // Picks the catalog no longer lists are no choice.
  assert.deepEqual(eventsOf({ all: false, picks: ["withdrawal.confirmed"] }, CATALOG), {
    ok: false,
    error: "Choose an event",
  });
});

test("a group box is ticked, mixed or empty; a full group clears and any other fills", () => {
  const payouts = eventGroups(CATALOG)[1].types;
  const some = { all: false, picks: [payouts[0]] };
  assert.equal(groupState(some, payouts), "mixed");
  assert.equal(groupState(flipGroup(some, payouts), payouts), "true");
  assert.equal(groupState(flipGroup(flipGroup(some, payouts), payouts), payouts), "false");
  assert.deepEqual(flipEvent(flipEvent(some, payouts[1]), payouts[1]), some);
  // Picks hidden again by All events, or made in another order, are no change.
  assert.equal(choiceChanged({ all: true, picks: [payouts[0]] }, null, CATALOG), false);
  assert.equal(
    choiceChanged({ all: false, picks: [payouts[1], payouts[0]] }, [payouts[0], payouts[1]], CATALOG),
    false,
  );
  assert.equal(choiceChanged({ all: false, picks: [payouts[0]] }, null, CATALOG), true);
  assert.equal(eventsWord(null), "All events");
  assert.equal(eventsWord(["payout.failed"]), "1 event");
  assert.equal(eventsWord(["payout.failed", "payout.queued"]), "2 events");
});

test("an endpoint URL is http or https without credentials or a fragment, and plain http is named", () => {
  for (const url of ["https://shop.example/hooks", "http://callback-app:3000/callback?source=nile2"])
    assert.equal(endpointUrlError(url), "", url);
  assert.equal(endpointUrlError("ftp://shop.example"), "Enter an http or https URL");
  assert.equal(endpointUrlError("shop.example/hooks"), "Enter an http or https URL");
  assert.equal(endpointUrlError("https://user:pass@shop.example"), "Remove the user name and password");
  assert.equal(endpointUrlError("https://shop.example/#"), "Remove the part after #");
  assert.equal(endpointUrlError(`https://shop.example/${"a".repeat(2048)}`), "Enter an http or https URL");
  assert.equal(unencrypted("http://shop.example"), true);
  assert.equal(unencrypted("HTTP://shop.example"), true);
  assert.equal(unencrypted("https://shop.example"), false);
});

test("the door reads exactly url, description and events: an empty or repeated event set is refused", () => {
  assert.deepEqual(parseEndpointCommand({ url: " https://shop.example/h ", events: null }), {
    ok: true,
    value: { url: "https://shop.example/h", description: "", events: null },
  });
  assert.deepEqual(
    parseEndpointCommand({ url: "https://shop.example/h", description: " Orders ", events: ["payout.failed"] }),
    { ok: true, value: { url: "https://shop.example/h", description: "Orders", events: ["payout.failed"] } },
  );
  for (const body of [
    { url: "https://shop.example/h", events: [] },
    { url: "https://shop.example/h", events: ["payout.failed", "payout.failed"] },
    { url: "https://shop.example/h", events: "payout.failed" },
    { url: "https://shop.example/h", events: [7] },
    { url: "https://shop.example/h", secret: "whsec_x" },
    { url: "https://shop.example/h", description: "я".repeat(256) },
    { url: "javascript:alert(1)" },
    { events: null },
    null,
    [],
    "https://shop.example/h",
  ]) {
    assert.equal(parseEndpointCommand(body).ok, false, JSON.stringify(body));
  }
  assert.equal(
    parseEndpointCommand({ url: "https://shop.example/h", description: "я".repeat(255) }).ok,
    true,
    "characters, not bytes",
  );
  assert.deepEqual(parseEventsCommand({ events: null }), { ok: true, value: { events: null } });
  for (const body of [{}, { events: [] }, { events: null, description: "x" }, null]) {
    assert.equal(parseEventsCommand(body).ok, false, JSON.stringify(body));
  }
  // A new endpoint with no description sends none: the backend refuses null there.
  assert.deepEqual(registerEndpointRequest({ url: "https://shop.example/h", description: "", events: null }), {
    url: "https://shop.example/h",
    events: null,
  });
});

test("deliveries read in the page's words; Retrying is what waits, and a failed or delivered one is sent again", () => {
  assert.deepEqual(
    ["delivered", "pending", "delivering", "failed", "superseded"].map((status) => deliveryMark(status).word),
    ["Delivered", "Retrying", "Retrying", "Failed", "Skipped"],
  );
  assert.equal(
    deliveriesQuery({ filter: "retrying", event: "payout.failed", cursor: "c1" }, 10).toString(),
    "limit=10&status=pending&event_type=payout.failed&cursor=c1",
  );
  assert.equal(deliveriesQuery({ filter: "all", event: "", cursor: "" }, 10).toString(), "limit=10");
  // Owner 11-30: delivered ones too; never one in flight or superseded, nor to a disabled endpoint.
  assert.deepEqual(
    ["failed", "delivered", "pending", "delivering", "superseded"].map((status) => sendsAgain({ status }, true)),
    [true, true, false, false, false],
  );
  assert.equal(sendsAgain({ status: "failed" }, false), false);
});

test("an allowed entry is an address or a CIDR range, listed once; one address reads without its mask", () => {
  for (const entry of ["10.0.0.5", "10.0.0.0/8", "fd00:ec2::254", "fc00::/7", "::1", "169.254.169.254"]) {
    assert.equal(allowlistEntryError(entry, []), "", entry);
  }
  for (const entry of ["merchant.example", "10.0.0.256", "10.0.0.0/33", "", "fc00::/129", "10.0.0"]) {
    assert.equal(allowlistEntryError(entry, []), "Enter an IP address or CIDR range", entry);
  }
  assert.equal(allowlistEntryError("10.0.0.5", ["10.0.0.5/32"]), "Already in the list");
  assert.equal(shownEntry("10.0.0.5/32"), "10.0.0.5");
  assert.equal(shownEntry("::1/128"), "::1");
  assert.equal(shownEntry("10.0.0.0/8"), "10.0.0.0/8");
});

test("an empty allowed list saves as blocked and keeps the saved list; the door reads exactly its two fields", () => {
  const saved = { block: false, allowlist: ["10.0.0.0/8"] };
  assert.deepEqual(privateAddressesRequest({ block: false, allowlist: [] }, saved), {
    block_private_addresses: true,
    allowlist: ["10.0.0.0/8"],
  });
  assert.deepEqual(privateAddressesRequest({ block: false, allowlist: ["10.0.0.5"] }, saved), {
    block_private_addresses: false,
    allowlist: ["10.0.0.5"],
  });
  assert.deepEqual(privateAddressesRequest({ block: true, allowlist: ["10.0.0.5"] }, saved), {
    block_private_addresses: true,
    allowlist: ["10.0.0.5"],
  });
  assert.deepEqual(parsePrivateAddressesCommand({ block_private_addresses: false, allowlist: [" 10.0.0.5 "] }), {
    ok: true,
    value: { block: false, allowlist: ["10.0.0.5"] },
  });
  for (const body of [
    { block_private_addresses: "false", allowlist: [] },
    { block_private_addresses: true },
    { allowlist: [] },
    { block_private_addresses: true, allowlist: [""] },
    { block_private_addresses: true, allowlist: Array(101).fill("10.0.0.1") },
    { block_private_addresses: true, allowlist: [], block: false },
    null,
  ]) {
    assert.equal(parsePrivateAddressesCommand(body).ok, false, JSON.stringify(body));
  }
});
