import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";
import { parse } from "yaml";

import {
  OPERATIONS,
  READERS,
  assetPageQuery,
  balancesQuery,
  countTreasuryRequest,
  createPayoutRequest,
  payoutFeeQuery,
  rateSourceRequest,
  refusalOf,
  type Operation,
} from "./publicApi.js";
import {
  deliveriesQuery,
  endpointsQuery,
  privateAddressesRequest,
  registerEndpointRequest,
  updateEventsRequest,
} from "../../custom/shared/webhooks.js";
import { toConsumedNonceRequest } from "../../custom/shared/consumedNonce.js";
import { toDepositGapCreditRequest } from "../../custom/shared/depositGapCredit.js";
import { toFailPayoutRequest } from "../../custom/shared/failPayout.js";
import { toApprovalSettingsRequest, toPayoutDecisionRequest } from "../../custom/shared/payoutApproval.js";
import { toPaymentArrivalsRequest } from "../../custom/shared/paymentArrivals.js";
import { toStartOverRequest } from "../../custom/shared/treasuryBinding.js";

// The adapter's contract: every field it reads of an answer, and every field it sends, is in the published specs.
const SPEC_FILES = ["fiatless-v1.yaml", "fiatless-operator.yaml"].map(
  (name) => new URL(`../../../../backend/api/${name}`, import.meta.url),
);

type Schema = Record<string, any>;
type Spec = Schema;

const loadSpecs = (): Spec[] => SPEC_FILES.map((file) => parse(readFileSync(file, "utf8")));

// The merchant and the operator spec as one; the backend's parity test keeps the components they share identical.
function loadSpec(): Spec {
  const [merchant, operator] = loadSpecs();
  const components: Schema = {};
  for (const kind of new Set([...Object.keys(merchant.components), ...Object.keys(operator.components)])) {
    components[kind] = { ...merchant.components[kind], ...operator.components[kind] };
  }
  // A path both specs hold (GET /coins is a merchant's, POST /coins an operator's) keeps every method.
  const paths: Schema = { ...merchant.paths };
  for (const [path, methods] of Object.entries(operator.paths))
    paths[path] = { ...paths[path], ...(methods as Schema) };
  return { ...merchant, paths, components };
}

function resolved(spec: Spec, schema: Schema | undefined): Schema {
  let current = schema ?? {};
  while (typeof current.$ref === "string") {
    current = current.$ref
      .slice(2)
      .split("/")
      .reduce((node: Schema, key: string) => node?.[key], spec);
    assert.ok(current, `unresolved reference ${schema?.$ref}`);
  }
  return current;
}

// One value of every field the schema defines, never null: a reader that misses a field cannot blame an absent one.
function example(spec: Spec, raw: Schema): unknown {
  const schema = resolved(spec, raw);
  if (schema.allOf) {
    const parts = schema.allOf.map((part: Schema) => example(spec, part));
    return parts.every((part: unknown) => part !== null && typeof part === "object" && !Array.isArray(part))
      ? Object.assign({}, ...parts)
      : parts[0];
  }
  const branches = schema.oneOf ?? schema.anyOf;
  if (branches)
    return example(spec, branches.find((branch: Schema) => resolved(spec, branch).type !== "null") ?? branches[0]);
  if ("const" in schema) return schema.const;
  if (Array.isArray(schema.enum)) return schema.enum.find((value: unknown) => value !== null);
  const type = Array.isArray(schema.type) ? schema.type.find((value: string) => value !== "null") : schema.type;
  if (type === "object" || schema.properties) {
    return Object.fromEntries(
      Object.entries(schema.properties ?? {}).map(([name, field]) => [name, example(spec, field as Schema)]),
    );
  }
  if (type === "array") return [example(spec, schema.items ?? {})];
  if (type === "integer" || type === "number") return 1;
  if (type === "boolean") return true;
  if (schema.format === "uuid") return "00000000-0000-4000-8000-000000000001";
  if (schema.format === "date-time") return "2026-11-24T10:00:00Z";
  return "1";
}

// The paths a reader reads that the example does not hold, and the public objects it hands on unread.
function readsOutside(answer: unknown, read: (body: unknown) => unknown): string[] {
  const outside: string[] = [];
  const watched = new WeakSet<object>();
  const watch = (value: unknown, path: string): unknown => {
    if (value === null || typeof value !== "object") return value;
    const proxy = new Proxy(value, {
      get(target, key, receiver) {
        const found = Reflect.get(target, key, receiver);
        if (typeof key === "symbol" || key === "toJSON" || key === "then") return found;
        if (!(key in target)) outside.push(`reads ${path}.${key}`);
        if (typeof found === "function") return found;
        return watch(found, Array.isArray(target) ? `${path}[]` : `${path}.${key}`);
      },
    });
    watched.add(proxy);
    return proxy;
  };
  const handedOn = (value: unknown, path: string) => {
    if (value === null || typeof value !== "object") return;
    if (watched.has(value)) {
      outside.push(`hands ${path} on: the backend's object, not a copy`);
      return;
    }
    for (const [key, field] of Object.entries(value)) handedOn(field, `${path}.${key}`);
  };
  handedOn(read(watch(answer, "body")), "answer");
  return outside;
}

// Every field sent is a property of the request schema, and every required one is sent.
function requestProblems(spec: Spec, raw: Schema, value: unknown, path: string): string[] {
  const schema = resolved(spec, raw);
  const branches = schema.oneOf ?? schema.anyOf ?? schema.allOf;
  if (branches && !schema.properties) {
    const objects = branches
      .map((branch: Schema) => resolved(spec, branch))
      .filter((branch: Schema) => branch.properties);
    if (objects.length === 0) return [];
    return requestProblems(
      spec,
      {
        properties: Object.assign({}, ...objects.map((part: Schema) => part.properties)),
        required: objects.flatMap((part: Schema) => part.required ?? []),
      },
      value,
      path,
    );
  }
  if (value === null || typeof value !== "object" || Array.isArray(value)) return [];
  const properties = schema.properties ?? {};
  const problems: string[] = [];
  for (const [name, field] of Object.entries(value)) {
    if (field === undefined) continue;
    // A map (additionalProperties with a schema) takes any name, each value of its schema.
    const entry = Object.hasOwn(properties, name)
      ? properties[name]
      : schema.additionalProperties !== null && typeof schema.additionalProperties === "object"
        ? schema.additionalProperties
        : null;
    if (entry === null) problems.push(`${path}.${name} is not in the spec`);
    else problems.push(...requestProblems(spec, entry, field, `${path}.${name}`));
  }
  for (const name of schema.required ?? []) {
    if ((value as Record<string, unknown>)[name] === undefined)
      problems.push(`${path}.${name} is required but not sent`);
  }
  return problems;
}

const operationOf = (spec: Spec, operation: Operation) => {
  const { method, path } = OPERATIONS[operation];
  return spec.paths?.[path]?.[method.toLowerCase()];
};

const jsonSchema = (spec: Spec, response: Schema) => resolved(spec, response).content?.["application/json"]?.schema;

/** Each problem of the adapter against a spec: a missing operation, a field read or sent that the spec lacks. */
function contractProblems(spec: Spec): string[] {
  const problems: string[] = [];
  for (const operation of Object.keys(OPERATIONS) as Operation[]) {
    const published = operationOf(spec, operation);
    if (published?.operationId !== operation) {
      problems.push(`${operation}: no ${OPERATIONS[operation].method} ${OPERATIONS[operation].path} in the spec`);
      continue;
    }
    for (const [status, response] of Object.entries(published.responses ?? {}) as [string, Schema][]) {
      const schema = jsonSchema(spec, response);
      if (!schema) continue;
      const answer = example(spec, schema);
      const read =
        Number(status) < 300 ? READERS[operation] : (body: unknown) => refusalOf(operation, Number(status), body);
      problems.push(
        ...readsOutside(answer, read as (body: unknown) => unknown).map(
          (problem) => `${operation} ${status}: ${problem}`,
        ),
      );
    }
    const sent = REQUESTS[operation];
    if (sent !== undefined) {
      const schema = published.requestBody?.content?.["application/json"]?.schema;
      if (!schema) problems.push(`${operation}: the spec takes no body`);
      else
        problems.push(...requestProblems(spec, schema, sent, "request").map((problem) => `${operation}: ${problem}`));
    }
  }
  return problems;
}

const ID = "6c1f9a52-3d4e-4f60-8a71-92b3c4d5e6f7";
const AUDIT = "0b8f7c0e-1f2a-4d3b-9c4d-5e6f7a8b9c0d";

// What the adapter sends on each door, built by the same code the doors run.
const REQUESTS: Partial<Record<Operation, unknown>> = {
  // The coin door forwards its checked command, every one of these fields (api/assets.ts COIN_FIELDS), and its row's id.
  createCoin: {
    code: "usdx",
    name: "USD X",
    symbol: "USDX",
    logo_url: "/static/usdx.svg",
    rate_sources: { kraken: "USDXUSD" },
    console_audit_event_id: AUDIT,
  },
  // The add-network door forwards its checked command: api/fiatless.ts BLOCKCHAIN_FIELDS.
  addEVMNetwork: {
    name: "Base",
    symbol: "ETH",
    chain_id: 8453,
    explorer_url: "https://basescan.org",
    native_name: "Ether",
    native_symbol: "ETH",
    native_decimals: 18,
    slip44: 60,
    signer_profile: "evm-hot-a",
    node_profile: "base-node",
    maximum_gas_limit: 200000,
    maximum_fee_per_gas_atomic: "1000000000",
    maximum_total_fee_atomic: "2000000000000000",
  },
  setRateSourceState: rateSourceRequest(
    {
      coin_code: "btc",
      provider: "kraken",
      enabled: true,
      reason: "back in the band",
    },
    AUDIT,
  ),
  createPayout: createPayoutRequest({
    submission_id: ID,
    asset_id: ID,
    amount: "1.5",
    destination: { address: "rTag", tag: 7 },
    fee_policy: "normal",
    reason: "refund",
  }),
  countTreasury: countTreasuryRequest(
    { network_id: ID, chain_asset_id: ID, position: 5, expected_gap: "1", reason: "top up" },
    AUDIT,
  ),
  failPayout: toFailPayoutRequest({ withdrawal_id: ID, reason: "never payable" }, AUDIT),
  setPayoutApproval: toApprovalSettingsRequest(
    {
      mode: "auto",
      destination_24h_usd: "5000",
      install_hour_usd: "10000",
      install_day_usd: "25000",
      install_hour_payouts: 60,
      install_day_payouts: 500,
      new_destinations_24h_usd: "1000",
      known_after_days: 3,
      reason: "reviewed the shipped limits",
    },
    AUDIT,
  ),
  approvePayout: toPayoutDecisionRequest({ withdrawal_id: ID, approve: true, reason: "finance checked" }, AUDIT),
  rejectPayout: toPayoutDecisionRequest({ withdrawal_id: ID, approve: false, reason: "not ours" }, AUDIT),
  failConsumedNoncePayout: toConsumedNonceRequest({ withdrawal_id: ID, reason: "another transaction took it" }, AUDIT),
  creditDepositGap: toDepositGapCreditRequest(
    { incident_id: ID, expected_delta: "2", reason: "decoder gap", tx_hash: "0x" + "ab".repeat(32) },
    AUDIT,
  ),
  startNetworkOver: toStartOverRequest(
    { network_id: ID, typed_name: "Tron Nile", reason: "the first start used another seed" },
    AUDIT,
  ),
  resolveUnrequestedArrivals: toPaymentArrivalsRequest(
    {
      transaction_id: ID,
      chain_asset_id: ID,
      decision: "accept",
      incidents: 1,
      amount: "3",
      review: "0123456789abcdef",
      reason: "asked for",
    },
    AUDIT,
  ),
  registerWebhookEndpoint: registerEndpointRequest({
    url: "https://shop.example/hooks",
    description: "Orders",
    events: ["payout.failed"],
  }),
  updateWebhookEndpoint: updateEventsRequest({ events: null }),
  setWebhookPrivateAddresses: privateAddressesRequest(
    { block: false, allowlist: ["10.0.0.5"] },
    { block: true, allowlist: [] },
  ),
};

test("every field the adapter reads or sends is in fiatless-v1.yaml or fiatless-operator.yaml", () => {
  assert.deepEqual(contractProblems(loadSpec()), []);
});

// The backend refuses a query parameter its operation does not take: a renamed one would empty New payout.
const QUERIES: Array<[Operation, URLSearchParams]> = [
  ["listWebhookEndpoints", endpointsQuery("disabled")],
  ["listWebhookDeliveries", deliveriesQuery({ filter: "failed", event: "payout.failed", cursor: "next-page" }, 10)],
  ["listAssets", assetPageQuery("next-page")],
  ["listBalances", balancesQuery(ID)],
  [
    "estimatePayoutFee",
    payoutFeeQuery({ asset_id: ID, address: "TJm5pRSampleNileDestination8hV2cYz", amount: "1.5", fee_policy: "fast" }),
  ],
];

function queryProblems(spec: Spec): string[] {
  return QUERIES.flatMap(([operation, query]) => {
    const taken = (operationOf(spec, operation)?.parameters ?? [])
      .map((parameter: Schema) => resolved(spec, parameter))
      .filter((parameter: Schema) => parameter.in === "query")
      .map((parameter: Schema) => parameter.name);
    return [...query.keys()]
      .filter((name) => !taken.includes(name))
      .map((name) => `${operation}: the query sends ${name}`);
  });
}

test("every query parameter the adapter sends is one its operation takes", () => {
  assert.deepEqual(queryProblems(loadSpec()), []);
  const renamed = loadSpec();
  renamed.paths["/balances"].get.parameters = renamed.paths["/balances"].get.parameters.map((parameter: Schema) =>
    parameter.name === "network" ? { ...parameter, name: "network_id" } : parameter,
  );
  assert.deepEqual(queryProblems(renamed), ["listBalances: the query sends network"], "a renamed parameter passes");
});

test("the contract check fails on a renamed field, a removed operation and a request field the spec dropped", () => {
  const renamed = loadSpec();
  const funding = renamed.components.schemas.TreasuryFunding.properties;
  funding.counted = funding.automatic;
  delete funding.automatic;
  assert.ok(
    contractProblems(renamed).some((problem) =>
      problem.startsWith("getTreasury 200: reads body.networks[].assets[].funding.automatic"),
    ),
    "a renamed answer field passes",
  );

  const paged = loadSpec();
  delete paged.components.schemas.AssetPage.properties.next_cursor;
  assert.ok(
    contractProblems(paged).some((problem) => problem.startsWith("listAssets 200: reads body.next_cursor")),
    "a removed cursor passes",
  );

  const moved = loadSpec();
  delete moved.paths["/admin/treasury/counts"];
  assert.ok(
    contractProblems(moved).includes("countTreasury: no POST /admin/treasury/counts in the spec"),
    "a moved path passes",
  );

  const dropped = loadSpec();
  delete dropped.components.schemas.CreatePayoutRequest.properties.asset;
  assert.ok(
    contractProblems(dropped).includes("createPayout: request.asset is not in the spec"),
    "a dropped request field passes",
  );

  const handed = loadSpec();
  assert.ok(
    readsOutside(example(handed, handed.components.schemas.TreasuryOverview), (body) => body).length > 0,
    "a reader that hands the backend's object on unread passes",
  );
});

test("a refusal is the backend's envelope on every route; anything else is its status, never [object Object]", () => {
  assert.deepEqual(
    refusalOf("failPayout", 409, {
      error: { code: "payout_not_queued", message: "the payout is sent" },
      request_id: "r1",
    }),
    { error: { code: "payout_not_queued", message: "the payout is sent" } },
  );
  assert.deepEqual(
    refusalOf("countTreasury", 409, {
      error: { code: "not_settled", message: "wait", not_settled_reason: "movement_unconfirmed" },
      request_id: "r1",
    }),
    { error: { code: "not_settled", message: "wait", rule: "movement_unconfirmed" } },
  );
  assert.deepEqual(
    refusalOf("listRates", 401, {
      error: { code: "authentication_required", message: "authentication required" },
      request_id: "r1",
    }),
    { error: { code: "authentication_required", message: "authentication required" } },
  );
  for (const body of [{ error: "unauthorized", request_id: "r1" }, null, "bad gateway", { error: null }]) {
    assert.deepEqual(refusalOf("listRates", 502, body), { error: "The backend answered 502" }, JSON.stringify(body));
  }
});

// ---- The inventory: no console file outside the adapter reads the published API ----

const ROOT = new URL("../../", import.meta.url);
const ADAPTER = "src/api/publicApi.ts";

function consoleSources(): Array<{ path: string; text: string }> {
  const sources: Array<{ path: string; text: string }> = [];
  for (const dir of ["src/", "custom/"]) {
    for (const name of readdirSync(new URL(dir, ROOT), { recursive: true, encoding: "utf8" })) {
      if (!/\.(ts|vue)$/.test(name) || /\.(test|e2e)\.ts$/.test(name) || name.startsWith("standin/")) continue;
      sources.push({ path: dir + name, text: readFileSync(new URL(dir + name, ROOT), "utf8") });
    }
  }
  return sources;
}

// A spec path as a pattern over console source: a {param} or a ${...} hole matches any one segment.
const HOLE = String.raw`(?:\$\{[^}]+\}|[^/?$]+)`;
const pathPattern = (path: string) =>
  new RegExp(
    "^" +
      path
        .split(/\{[^}]+\}/)
        .map((part) => part.replace(/[.*+?^$()|[\]\\]/g, "\\$&"))
        .join(HOLE) +
      "(?:\\?|$)",
  );

// The adapter owns every merchant operation and each operator operation it lists; the operator's other doors the
// console still proxies itself.
function adapterPaths(): string[] {
  const [merchant, operator] = loadSpecs();
  const listed = new Set<string>(Object.values(OPERATIONS).map(({ path }) => path));
  return [...Object.keys(merchant.paths), ...Object.keys(operator.paths).filter((path) => listed.has(path))];
}

test("only the adapter calls an operation of the published API", () => {
  const published = adapterPaths().map(pathPattern);
  const calls: string[] = [];
  const outside: string[] = [];
  for (const { path, text } of consoleSources()) {
    for (const [, called] of text.matchAll(/\/api\/v1(\/[^`"'\s]*)/g)) {
      calls.push(`${path}: ${called}`);
      if (path !== ADAPTER && published.some((pattern) => pattern.test(called))) outside.push(`${path}: ${called}`);
    }
  }
  // Anti-vacuity: the sweep and listing doors the adapter does not list are found too, and stay where they are.
  assert.ok(
    calls.some((call) => call.startsWith("src/api/sweeps.ts: /sweeps/")),
    `the scan found ${calls.length} calls`,
  );
  assert.ok(
    published.some((pattern) => pattern.test("/admin/payouts/${id}/fail")),
    "the pattern misses a hole",
  );
  assert.ok(
    !published.some((pattern) => pattern.test("/transactions/${id}/bitcoin-flow")),
    "the pattern runs past a segment",
  );
  assert.deepEqual(outside, [], `published operations called outside ${ADAPTER}:\n  ${outside.join("\n  ")}`);
  assert.doesNotMatch(
    readFileSync(new URL(ADAPTER, ROOT), "utf8"),
    /proxyToFiatless/,
    "the adapter hands an answer on unread",
  );
});

// Readers that take the console's own catalog or the adapter's shapes; a public field name read here is a public read.
const OWN_READS_ONLY: Record<string, string[]> = {
  "custom/shared/withdrawalForm.ts": [
    "chain_code",
    "coin_id",
    "asset_key",
    "capabilities",
    "next_cursor",
    "has_more",
    "network_id",
    "explorer_url",
  ],
  "custom/lib/catalogData.ts": ["next_cursor", "has_more", "capabilities", "confirmation_policy", "asset_key"],
  "custom/lib/payoutList.ts": ["coin_id"],
  "custom/shared/homeBalances.ts": ["coin_id"],
};

const readsOf = (text: string, name: string) =>
  [...text.matchAll(new RegExp(`(?:\\?\\.|\\.)\\s*${name}\\b|\\[\\s*["'\`]${name}["'\`]\\s*\\]`, "g"))].length;

test("the moved readers read none of the public fields they used to", () => {
  const sources = new Map(consoleSources().map(({ path, text }) => [path, text]));
  const found: string[] = [];
  for (const [file, names] of Object.entries(OWN_READS_ONLY)) {
    const text = sources.get(file);
    assert.ok(text !== undefined, `${file} is gone: move its line`);
    for (const name of names) if (readsOf(text, name) > 0) found.push(`${file}: .${name}`);
  }
  assert.equal(readsOf("network?.chain_code ?? row['chain_code']", "chain_code"), 2, "the read pattern misses a read");
  assert.deepEqual(found, [], `public fields read outside ${ADAPTER}:\n  ${found.join("\n  ")}`);
});
