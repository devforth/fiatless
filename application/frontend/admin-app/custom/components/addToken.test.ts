import { button, mountPage, openDialog, sent, settle, type Answer } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

const TRON = "b5b50000-0000-4000-8000-0000000000e1";
const SEPOLIA = "b5b50000-0000-4000-8000-0000000000e2";
const CONTRACT = "TDzBZRCi3zVho5wsEmYVRBu5GDijUtYS4U";
const TOKEN = {
  network_id: TRON,
  standard: "tron_trc20",
  contract: CONTRACT,
  name: "Devforth",
  symbol: "DFCN",
  decimals: 18,
  asset_id: null,
  already_admitted: false,
  state: null,
};

// Holds the next request to this route ("METHOD /path" under /admin/api) until the returned function answers it, or
// fails it as a dropped connection does.
function hold(route: string): (answer: Answer | "unreachable") => void {
  const standIn = globalThis.fetch;
  let release!: (answer: Answer | "unreachable") => void;
  const answered = new Promise<Answer | "unreachable">((resolve) => (release = resolve));
  globalThis.fetch = async (input: string | URL | Request, init?: RequestInit) => {
    const url = new URL(String(input), "http://127.0.0.1:3500");
    if (`${init?.method ?? "GET"} ${url.pathname.replace(/^\/admin\/api/, "")}` !== route) return standIn(input, init);
    globalThis.fetch = standIn;
    const answer = await answered;
    if (answer === "unreachable") throw new TypeError("fetch failed");
    return new Response(JSON.stringify(answer.body ?? {}), {
      status: answer.status ?? 200,
      headers: { "Content-Type": "application/json" },
    });
  };
  return release;
}

// The dialog open, a network chosen and the contract typed, as an operator fills it.
async function filled() {
  const page = await mountPage("components/AddToken.vue", {
    keys: [],
    props: { adminUser: { permissions: ["custom:blockchains.configure"] }, trigger: "button" },
    routes: {
      "GET /catalog": {
        body: {
          networks: [
            { id: TRON, name: "tron", network: "nile" },
            { id: SEPOLIA, name: "ethereum", network: "sepolia" },
          ],
        },
      },
      "GET /coins": { body: { data: [] } },
      [`GET /networks/${TRON}/assets/describe?contract=${CONTRACT}`]: { body: TOKEN },
      [`POST /networks/${TRON}/assets`]: { status: 202, body: {} },
    },
  });
  await button(page, "Add token")!.trigger("click");
  await settle();
  await choose(0);
  await openDialog().find('input[type="text"]').setValue(CONTRACT);
  return page;
}

async function choose(network: number) {
  const select = openDialog().find("select");
  (select.element as HTMLSelectElement).selectedIndex = network;
  await select.trigger("change");
}

const press = async (name: string) => {
  await button(openDialog(), name)!.trigger("click");
  await settle();
};

const described = () => openDialog().text().includes("Decimals");

test("a lookup answer for a network the form no longer holds is dropped, a refusal too", async () => {
  await filled();
  await press("Look up");
  assert.ok(described(), "the positive lookup described nothing: the rest proves nothing");

  for (const answer of [
    { body: TOKEN },
    { status: 400, body: { error: "Not a token contract" } },
    "unreachable",
  ] as const) {
    await filled();
    const release = hold(`GET /networks/${TRON}/assets/describe`);
    await press("Look up");
    await choose(1);
    release(answer);
    await settle();
    assert.ok(!described(), `the tron answer was shown for sepolia: ${JSON.stringify(answer)}`);
    assert.ok(!openDialog().find('[role="alert"]').exists(), `the tron refusal was shown for sepolia`);
    assert.ok(button(openDialog(), "Look up"), "Look up is not offered again");
  }
});

test("Add token admits the looked-up contract on the network it was read on, whatever the form holds by then", async () => {
  await filled();
  await press("Look up");
  await openDialog().findAll('input[type="text"]').at(-1)!.setValue("listing the test token");
  const release = hold("POST /coins");
  await press("Add token");
  await choose(1);
  release({ status: 201, body: {} });
  await settle();
  assert.deepEqual(
    sent.filter((request) => request.route.endsWith("/assets")),
    [
      {
        route: `POST /networks/${TRON}/assets`,
        body: { contract: CONTRACT, coin: "dfcn", decimals: 18, reason: "listing the test token" },
      },
    ],
  );
});
