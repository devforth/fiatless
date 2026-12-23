import { button, drawn, mountPage, posted, sent, settle } from "../standin/mount.js";
import { navigations } from "../standin/spa.js";

import assert from "node:assert/strict";
import test from "node:test";

const ENDPOINT = "b5b50000-0000-4000-8000-0000000000c1";
const DELIVERY = "b5b50000-0000-4000-8000-0000000000d1";
const TYPES = ["transaction.confirmed", "payout.failed"];
const WEBHOOKS = {
  endpoints: [
    {
      id: ENDPOINT,
      url: "https://shop.example.invalid/hooks",
      description: "the shop",
      status: "active",
      events: null,
      created_at: "2026-12-01T10:00:00Z",
    },
  ],
  more_disabled: false,
  catalog: { event_types: TYPES, endpoint_limit: 50, max_attempts: 12 },
  private_addresses: { block: true, allowlist: [] },
};
const FAILED = {
  id: DELIVERY,
  endpoint_id: ENDPOINT,
  event: { id: "b5b50000-0000-4000-8000-0000000000e9", type: "payout.failed" },
  status: "failed",
  attempts: 12,
  last_code: 500,
  next_attempt_at: null,
  created_at: "2026-12-01T10:00:00Z",
};
const REPLAY = `POST /webhooks/deliveries/${DELIVERY}/replay`;
const MANAGE = ["custom:webhooks.manage"];
const open = (keys: string[], address: { query?: Record<string, string>; meta?: Record<string, unknown> } = {}) =>
  mountPage("pages/Webhooks.vue", {
    keys,
    ...address,
    routes: {
      "GET /webhooks": { body: WEBHOOKS },
      "GET /webhooks/deliveries?filter=all&event=&cursor=": { body: { rows: [FAILED], next: null } },
      "GET /webhooks/deliveries?filter=failed&event=&cursor=": { body: { rows: [], next: null } },
      [REPLAY]: { status: 201, body: {} },
    },
  });
type Page = Awaited<ReturnType<typeof open>>;
const shown = (page: Page) => ({
  endpoints: page.find('[aria-labelledby="webhooks-endpoints"]').isVisible(),
  privateAddresses: page.find('[aria-labelledby="webhooks-private"]').isVisible(),
  deliveries: page.find('section[aria-label="Webhook deliveries"]').exists(),
  add: drawn(page, "Add endpoint"),
});
const ENDPOINTS_TAB = { endpoints: true, privateAddresses: true, deliveries: false, add: true };
const DELIVERIES_TAB = { endpoints: false, privateAddresses: false, deliveries: true, add: false };

test("Webhooks opens on its endpoints, on the Deliveries tab by ?tab= or the old address, and a click writes the tab", async () => {
  assert.deepEqual(shown(await open(MANAGE)), ENDPOINTS_TAB);
  assert.deepEqual(shown(await open(MANAGE, { query: { tab: "deliveries" } })), DELIVERIES_TAB);
  assert.deepEqual(
    shown(await open(MANAGE, { query: { tab: "endpoints" }, meta: { tab: "deliveries" } })),
    ENDPOINTS_TAB,
  );

  const old = await open(MANAGE, { meta: { tab: "deliveries" } });
  assert.deepEqual(shown(old), DELIVERIES_TAB);
  assert.equal(button(old, "Deliveries")!.attributes("aria-pressed"), "true");
  await button(old, "Endpoints")!.trigger("click");
  await settle();
  assert.deepEqual(navigations, [{ query: { tab: "endpoints" } }]);
  assert.deepEqual(shown(old), ENDPOINTS_TAB);
});

test("an unsaved choice of an endpoint's events survives a look at the deliveries", async () => {
  const page = await open(MANAGE);
  await button(page, WEBHOOKS.endpoints[0].url)!.trigger("click");
  const every = () => page.find('.webhooks-strip input[type="checkbox"]').element as HTMLInputElement;
  const before = every().checked;
  await page.find('.webhooks-strip input[type="checkbox"]').setValue(!before);
  for (const tab of ["Deliveries", "Endpoints"]) {
    await button(page, tab)!.trigger("click");
    await settle();
  }
  assert.equal(every().checked, !before);
});

test("the Deliveries tab names each delivery's endpoint, filters, and sends one again only with the manage key", async () => {
  const observer = await open(["custom:webhooks.read"], { query: { tab: "deliveries" } });
  assert.ok(observer.text().includes("shop.example.invalid"));
  assert.equal(drawn(observer, /^Send again/), false);

  const page = await open(MANAGE, { query: { tab: "deliveries" } });
  assert.equal(sent.filter(({ route }) => route === "GET /webhooks").length, 1, "the endpoints are read twice");
  assert.deepEqual(
    page.findAll("#deliveries-event option").map((option) => option.text()),
    ["All events", ...TYPES, "endpoint.test"],
  );
  await button(page, "payout.failed")!.trigger("click");
  assert.ok(page.find(`#delivery-${DELIVERY}`).text().includes("12 of 12"));
  await button(page, "Send again: payout.failed to shop.example.invalid")!.trigger("click");
  await settle();
  assert.deepEqual(posted(), [{ route: REPLAY, body: {} }]);
  assert.equal(drawn(page, /^Send again/), false);
  await button(page, "Failed")!.trigger("click");
  await settle();
  assert.ok(page.text().includes("No deliveries match"));
});
