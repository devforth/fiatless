import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  assetOptions,
  destinationTypeFor,
  errorMessageOf,
  FEE_POLICIES,
  formProblems,
  leftAfter,
  mintSubmissionId,
  notSpendableReason,
  parseWithdrawalSubmission,
  payoutNetworks,
  reviewWarnings,
  sendPayout,
  toCreateWithdrawalRequest,
  usesDestinationTag,
  validateAmount,
  validateTag,
} from "./withdrawalForm.js";

const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

test("an amount is a plain positive decimal string, passed on untouched", () => {
  for (const amount of ["1", "0.000001", "125.500000", "12.5", "0.1", "1000000000000000000000000"]) {
    assert.deepEqual(validateAmount(amount), { ok: true, value: amount }, amount);
  }
  for (const bad of [
    12.5, 1, "1e3", "1.5E-7", "Infinity", "NaN", "-1", "+1", "01", ".5", "1.", "12,5",
    " 12.5", "12.5 ", "0x10", "0", "0.0", "0.000", "", null, undefined, true, {}, ["1"],
  ]) {
    assert.equal(validateAmount(bad).ok, false, `accepted ${JSON.stringify(bad)}`);
  }
});

test("an amount finer than the asset's decimals is refused with the number named", () => {
  assert.deepEqual(validateAmount("0.000001", 6), { ok: true, value: "0.000001" });
  const outcome = validateAmount("0.0000001", 6);
  assert.equal(outcome.ok, false);
  assert.match(outcome.ok ? "" : outcome.error, /6 decimal places; 7 were given/);
  assert.equal(validateAmount("1.5", 0).ok, false);
  assert.equal(validateAmount("15", 0).ok, true);
  assert.equal(validateAmount("0.000000000001", null).ok, true);
});

test("a destination tag is an XRPL-only unsigned 32-bit integer; memo is never offered", () => {
  assert.equal(usesDestinationTag("xrpl"), true);
  for (const chain of ["tron", "ethereum", "bsc", "bitcoin", "solana", "evm-137", "XRPL", "", undefined, null]) {
    assert.equal(usesDestinationTag(chain), false, String(chain));
  }
  assert.deepEqual(validateTag(""), { ok: true, value: null });
  assert.deepEqual(validateTag(undefined), { ok: true, value: null });
  assert.deepEqual(validateTag(null), { ok: true, value: null });
  assert.deepEqual(validateTag("0"), { ok: true, value: 0 });
  assert.deepEqual(validateTag("4294967295"), { ok: true, value: 4294967295 });
  assert.deepEqual(validateTag(12345), { ok: true, value: 12345 });
  for (const bad of ["4294967296", "-1", "1.5", "abc", "01", " 1", "1 ", 1.5, -1, 1e10, "1e3", {}, true]) {
    assert.equal(validateTag(bad).ok, false, `accepted ${JSON.stringify(bad)}`);
  }
});

test("a Solana token names the wallet owner; everything else is an address", () => {
  assert.equal(destinationTypeFor("solana_spl"), "wallet_owner");
  assert.equal(destinationTypeFor("solana_token_2022"), "wallet_owner");
  for (const standard of ["native", "evm_erc20", "tron_trc20", "tron_trc10", "xrpl_issued", "legacy_contract", undefined]) {
    assert.equal(destinationTypeFor(standard), "address", String(standard));
  }
});

const submission = {
  submission_id: "5e2d1f8a-3c4b-4d6e-8f90-1a2b3c4d5e6f",
  asset_id: "311d52dc-f56b-40b3-b77d-b68fab806e29",
  amount: "125.500000",
  destination: { type: "address", address: " TVjsyZ7fYF3qLF6BQgPmTEZy1xrNNyVAAA ", tag: "" },
  fee_policy: "normal",
  reason: "  payout batch 7 ",
};

test("a submission is re-validated at the boundary and becomes exactly the contract's request", () => {
  const parsed = parseWithdrawalSubmission(submission);
  assert.ok(parsed.ok, parsed.ok ? "" : parsed.error);
  assert.deepEqual(parsed.value, {
    submission_id: submission.submission_id,
    asset_id: submission.asset_id,
    amount: "125.500000",
    destination: { type: "address", address: "TVjsyZ7fYF3qLF6BQgPmTEZy1xrNNyVAAA", tag: null },
    fee_policy: "normal",
    reason: "payout batch 7",
  });
  assert.deepEqual(toCreateWithdrawalRequest(parsed.value), {
    source: "treasury",
    asset_id: submission.asset_id,
    amount: "125.500000",
    destination: { type: "address", address: "TVjsyZ7fYF3qLF6BQgPmTEZy1xrNNyVAAA" },
    fee_policy: "normal",
    // Codex F02: the backend replays a reference at any age, so a Retry past the key's 24 hours cannot pay twice.
    external_id: `console:${submission.submission_id}`,
  });

  const tagged = parseWithdrawalSubmission({
    ...submission,
    destination: { type: "address", address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH", tag: "12345" },
  });
  assert.ok(tagged.ok);
  assert.deepEqual(toCreateWithdrawalRequest(tagged.value).destination, {
    type: "address",
    address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH",
    tag: 12345,
  });

  const owner = parseWithdrawalSubmission({
    ...submission,
    destination: { type: "wallet_owner", address: "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin" },
  });
  assert.ok(owner.ok);
  assert.equal(toCreateWithdrawalRequest(owner.value).destination.type, "wallet_owner");
});

test("every bad field is refused by name", () => {
  const refused = (patch: Record<string, unknown>, pattern: RegExp) => {
    const outcome = parseWithdrawalSubmission({ ...submission, ...patch });
    assert.equal(outcome.ok, false, `accepted ${JSON.stringify(patch)}`);
    assert.match(outcome.ok ? "" : outcome.error, pattern, JSON.stringify(patch));
  };
  refused({ submission_id: undefined }, /Submission id/);
  refused({ submission_id: "not-a-uuid" }, /Submission id/);
  refused({ asset_id: "42" }, /Asset id/);
  refused({ amount: 125.5 }, /Amount/);
  refused({ amount: "1e3" }, /Amount/);
  refused({ destination: { type: "token_account", address: "x" } }, /Destination type/);
  refused({ destination: { address: "x" } }, /Destination type/);
  refused({ destination: { type: "address", address: "" } }, /address is required/);
  refused({ destination: { type: "address", address: "a b" } }, /single address/);
  refused({ destination: { type: "address", address: "x".repeat(513) } }, /single address/);
  refused({ destination: { type: "address", address: "x", tag: "-1" } }, /Destination tag/);
  refused({ destination: { type: "address", address: "x", memo: "hello" } }, /memo/);
  refused({ destination: undefined }, /Destination type/);
  refused({ fee_policy: "cheap" }, /Fee policy/);
  refused({ fee_policy: undefined }, /Fee policy/);
  refused({ reason: "   " }, /reason/);
  refused({ reason: undefined }, /reason/);
  assert.equal(parseWithdrawalSubmission(null).ok, false);
  assert.equal(parseWithdrawalSubmission([submission]).ok, false);
  assert.equal(parseWithdrawalSubmission("{}").ok, false);
  assert.deepEqual([...FEE_POLICIES], ["slow", "normal", "fast"]);
});

test("a refusal is shown as the backend wrote it", () => {
  assert.equal(
    errorMessageOf(
      { error: { code: "asset_unavailable", message: "asset is not enabled for withdrawal" }, request_id: "r1" },
      422,
    ),
    "asset is not enabled for withdrawal (asset_unavailable)",
  );
  assert.equal(
    errorMessageOf({ error: "Your role may not perform withdrawals.create" }, 403),
    "Your role may not perform withdrawals.create",
  );
  assert.equal(errorMessageOf({ error: { message: "no code" } }, 400), "no code");
  assert.equal(errorMessageOf(null, 502), "The request failed with status 502");
  assert.equal(errorMessageOf("<html>", 504), "The request failed with status 504");
  assert.equal(errorMessageOf({ error: "" }, 500), "The request failed with status 500");
});

test("the asset select lists only what can be paid out, each naming its network", () => {
  const networks = [
    { id: "n-tron", name: "TRON Nile", chain_code: "tron" },
    { id: "n-xrpl", name: "XRPL Testnet", chain_code: "xrpl" },
    { id: "n-sol", name: "Solana Devnet", chain_code: "solana" },
  ];
  const assets = [
    { id: "a-usdt-tron", network_id: "n-tron", symbol: "USDT", standard: "tron_trc20", decimals: 6, capabilities: { withdraw: true } },
    { id: "a-trx", network_id: "n-tron", symbol: "TRX", standard: "native", decimals: 6, capabilities: { withdraw: true } },
    { id: "a-xrp", network_id: "n-xrpl", symbol: "XRP", standard: "native", decimals: null, capabilities: { withdraw: true } },
    { id: "a-usdc-sol", network_id: "n-sol", symbol: "USDC", standard: "solana_spl", decimals: 6, capabilities: { withdraw: true } },
    { id: "a-orphan", network_id: "n-gone", symbol: "ORPHAN", standard: "native", decimals: 18, capabilities: { withdraw: true } },
    { id: "a-off", network_id: "n-tron", symbol: "OFF", standard: "native", decimals: 6, capabilities: { withdraw: false } },
    { id: "a-unknown", network_id: "n-tron", symbol: "UNK", standard: "native", decimals: 6 },
    { symbol: "no id", capabilities: { withdraw: true } },
  ];
  const options = assetOptions(assets, networks);
  assert.deepEqual(
    options.map((option) => option.label),
    [
      "USDC · Solana Devnet",
      "TRX · TRON Nile",
      "USDT · TRON Nile",
      "ORPHAN · unknown network",
      "XRP · XRPL Testnet",
    ],
  );
  const xrp = options.find((option) => option.value === "a-xrp")!;
  assert.equal(xrp.usesTag, true);
  assert.equal(xrp.decimals, null);
  assert.equal(xrp.destinationType, "address");
  assert.equal(xrp.networkId, "n-xrpl");
  assert.equal(xrp.chainCode, "xrpl");
  assert.equal(xrp.standard, "native");
  const usdc = options.find((option) => option.value === "a-usdc-sol")!;
  assert.equal(usdc.usesTag, false);
  assert.equal(usdc.destinationType, "wallet_owner");
  const usdt = options.find((option) => option.value === "a-usdt-tron")!;
  assert.equal(usdt.usesTag, false);
  assert.equal(usdt.decimals, 6);
  assert.equal(usdt.destinationType, "address");
  assert.equal(usdt.networkId, "n-tron");
  assert.deepEqual(assetOptions([], []), []);
});

test("the payout form does not call every held-back balance blocked", () => {
  const form = readFileSync(new URL("./NewPayout.vue", import.meta.url), "utf8");
  assert.equal(/payouts are blocked/i.test(form), false, "NewPayout.vue says 'payouts are blocked' whatever the reason");
  assert.ok(/notSpendableReason\(ledger, option, reserves\)/.test(form), "the line does not come from notSpendableReason with the reserves");
  // Available is the payout gates' own figure, fees and floors off; never the ledger against the chain.
  assert.ok(/available\.value = payableOf\(custodyBody\.networks, id\)/.test(form), "Available is not the backend's payable");
  assert.ok(/fetch\("\/admin\/api\/treasury", options\)/.test(form), "the payout form does not read the treasury");
});

test("the payout page mints its submission id once per review, and Retry sends that same submission", () => {
  const page = readFileSync(new URL("./NewPayout.vue", import.meta.url), "utf8");
  const script = page.slice(page.indexOf("<script"));
  assert.equal(script.match(/mintSubmissionId\(\)/g)?.length, 1, "a submission id is minted somewhere else too");
  assert.match(script, /function review\(\)[\s\S]*?submission\.value = \{[\s\S]*?submission_id: mintSubmissionId\(\)/);
  assert.match(script, /async function send\(\)[\s\S]*?sendPayout\(submission\.value\)/);
  // Retry is the same send: no new id, no new body.
  assert.match(page, /@click="send"[^>]*>Retry</);
  // The own-address warning belongs to the review it was asked for: an earlier review's late answer is dropped.
  assert.match(script, /checkDestination\(option\.networkId, address\.value\.trim\(\), submission\.value\.submission_id\)/);
  assert.match(script, /if \(submission\.value\?\.submission_id === forSubmission\) own\.value = answer;/);
  assert.match(page, /can\(core\.adminUser, "custom:withdrawals\.create"\)/);
});

const sent = {
  submission_id: "5e2d1f8a-3c4b-4d6e-8f90-1a2b3c4d5e6f", asset_id: "311d52dc-f56b-40b3-b77d-b68fab806e29", amount: "40.00",
  destination: { type: "address" as const, address: "TJm5pRSampleNileDestination8hV2cYz", tag: null }, fee_policy: "normal" as const,
  reason: "refund for order 2292",
};

test("a send with no answer, or a lost backend, is unknown; a refusal is the backend's words; a 2xx is the payout", async () => {
  const answer = (status: number, body: unknown) => async () => new Response(JSON.stringify(body), { status });
  assert.deepEqual(await sendPayout(sent, async () => { throw new TypeError("Failed to fetch"); }),
    { kind: "unknown", message: "The request did not complete." });
  assert.deepEqual(await sendPayout(sent, answer(504, { error: "The backend did not answer" })),
    { kind: "unknown", message: "The backend did not answer" });
  assert.equal((await sendPayout(sent, answer(502, null))).kind, "unknown");
  assert.deepEqual(await sendPayout(sent, answer(422, { error: { code: "asset_unavailable", message: "asset is not enabled" } })),
    { kind: "refused", message: "asset is not enabled (asset_unavailable)" });
  assert.deepEqual(await sendPayout(sent, answer(202, { id: "c17401b0-2256-438c-b9fd-4b860c9216a7", status: "queued" })),
    { kind: "done", id: "c17401b0-2256-438c-b9fd-4b860c9216a7", status: "queued" });
});

test("a Retry after an unknown result reaches the backend under the first send's Idempotency-Key", async () => {
  const posted: { url: string; body: unknown }[] = [];
  let calls = 0;
  const browser = async (url: string | URL | Request, init?: RequestInit) => {
    posted.push({ url: String(url), body: JSON.parse(String(init?.body)) });
    calls += 1;
    if (calls === 1) throw new TypeError("Failed to fetch");
    return new Response(JSON.stringify({ id: "c17401b0-2256-438c-b9fd-4b860c9216a7", status: "queued" }), { status: 202 });
  };
  assert.equal((await sendPayout(sent, browser)).kind, "unknown");
  assert.equal((await sendPayout(sent, browser)).kind, "done");
  assert.deepEqual(posted.map((post) => post.url), ["/admin/api/withdrawals", "/admin/api/withdrawals"]);

  // Both bodies through the console's own route: the backend sees one key twice, so it queues one payout.
  const { initWithdrawalsApi } = await import("../api/withdrawals.js");
  const routes: { method: string; path: string; handler: (req: unknown, res: unknown) => Promise<void> }[] = [];
  initWithdrawalsApi({ get: () => undefined, post: (path: string, handler: never) => routes.push({ method: "POST", path, handler }) } as never, {
    express: { authorize: (handler: unknown) => handler },
    resource: () => ({ create: async () => ({ ok: true }) }),
  } as never);
  const keys: string[] = [];
  const realFetch = globalThis.fetch;
  const realKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "console-service-key";
  globalThis.fetch = (async (_url: string | URL | Request, init?: RequestInit) => {
    keys.push(String((init?.headers as Record<string, string>)["Idempotency-Key"]));
    return new Response(JSON.stringify({ id: "c17401b0-2256-438c-b9fd-4b860c9216a7", status: "queued" }), { status: 202 });
  }) as typeof fetch;
  try {
    for (const post of posted) {
      const res = { status: () => res, json: () => res, setHeader: () => res, send: () => res, end: () => res };
      await routes[0].handler({ adminUser: { pk: "u", dbUser: { id: "u", email: "ops@example.com", role: "operator" },
        permissions: ["custom:withdrawals.create"] }, body: post.body }, res);
    }
  } finally {
    globalThis.fetch = realFetch;
    if (realKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = realKey;
  }
  assert.deepEqual(keys, [sent.submission_id, sent.submission_id]);
});

test("the network and asset pickers group the payable assets by network, native first", () => {
  const networks = [
    { id: "n-tron", name: "Tron", network: "NILE", chain_code: "tron" },
    { id: "n-btc", name: "Bitcoin", network: "SIGNET", chain_code: "bitcoin" },
  ];
  const assets = [
    { id: "a-usdt", coin_id: "c-usdt", network_id: "n-tron", symbol: "USDT", standard: "tron_trc20", decimals: 6, capabilities: { withdraw: true } },
    { id: "a-trx", coin_id: "c-trx", network_id: "n-tron", symbol: "TRX", standard: "native", decimals: 6, capabilities: { withdraw: true } },
    { id: "a-btc", coin_id: "c-btc", network_id: "n-btc", symbol: "BTC", standard: "native", decimals: 8, capabilities: { withdraw: true } },
  ];
  const grouped = payoutNetworks(assetOptions(assets, networks));
  assert.deepEqual(grouped.map((network) => `${network.title}/${network.chain}: ${network.assets.map((asset) => asset.symbol).join(",")}`),
    ["Bitcoin Signet/Bitcoin: BTC", "Tron Nile/Tron: TRX,USDT"]);
  assert.equal(grouped[1].assets[1].coinId, "c-usdt");
});

test("the form names a typed field's problem in a few words, the same rules the route applies", () => {
  const ok = { amount: "", to: "", tag: "" };
  assert.deepEqual(formProblems({ amount: "", decimals: 6, address: "", tag: "", tagged: true }), ok, "nothing typed, nothing said");
  assert.deepEqual(formProblems({ amount: "40.00", decimals: 6, address: "TJm5pR", tag: "7", tagged: true }), ok);
  for (const amount of ["12,5", "1e3", "-1", "0", ".5", "01"]) {
    assert.equal(formProblems({ amount, decimals: 6, address: "", tag: "", tagged: false }).amount, "Use a number like 12.5", amount);
  }
  assert.equal(formProblems({ amount: "0.0000001", decimals: 6, address: "", tag: "", tagged: false }).amount, "At most 6 decimals");
  assert.equal(formProblems({ amount: "0.0000001", decimals: null, address: "", tag: "", tagged: false }).amount, "");
  assert.equal(formProblems({ amount: "", decimals: 6, address: "T a", tag: "", tagged: false }).to, "One address, no spaces");
  assert.equal(formProblems({ amount: "", decimals: 6, address: "x".repeat(513), tag: "", tagged: false }).to, "One address, no spaces");
  assert.equal(formProblems({ amount: "", decimals: 6, address: "", tag: "4294967296", tagged: true }).tag, "Whole number up to 4294967295");
  assert.equal(formProblems({ amount: "", decimals: 6, address: "", tag: "x", tagged: false }).tag, "", "no tag field, no tag problem");
  // Every amount the form passes, the route passes too.
  for (const amount of ["40.00", "0.000001", "15"]) assert.equal(validateAmount(amount, 6).ok, true, amount);
});

test("what is left after the amount, or how short the treasury is; unknown until both are known", () => {
  assert.deepEqual(leftAfter("850", "40.00"), { short: false, value: "810" });
  assert.deepEqual(leftAfter("0.0081", "0.0085"), { short: true, value: "0.0004" });
  assert.deepEqual(leftAfter("5", "5"), { short: false, value: "0" });
  assert.equal(leftAfter(null, "1"), null);
  assert.equal(leftAfter("5", "abc"), null);
});

test("the review warns about our own addresses, a missing tag and a short treasury, and always that a payout is final", () => {
  assert.deepEqual(reviewWarnings({ own: { kind: "treasury", network: "Tron Nile" }, tagged: false, tag: "", short: null, symbol: "TRX" }),
    ["This is the Tron Nile treasury.", "A sent payout cannot be recalled."]);
  assert.deepEqual(reviewWarnings({ own: { kind: null }, tagged: true, tag: "", short: "0.0004", symbol: "XRP" }),
    ["No tag. Check the recipient needs none.", "0.0004 XRP short. It will wait for funds.", "A sent payout cannot be recalled."]);
  assert.deepEqual(reviewWarnings({ own: null, tagged: true, tag: "7", short: null, symbol: "XRP" }), ["A sent payout cannot be recalled."]);
});

test("a balance the ledger holds back says which of the API's cases it is", () => {
  const xrp = { networkId: "n-xrpl", chainCode: "xrpl", standard: "native", symbol: "XRP" };
  const sol = { networkId: "n-sol", chainCode: "solana", standard: "native", symbol: "SOL" };
  const usdt = { networkId: "n-eth", chainCode: "ethereum", standard: "evm_erc20", symbol: "USDT" };
  const reserves = [{ blockchain_id: "n-xrpl", reserve: "10.000000" }];
  const unspendable = (confirmed: string, held = "0") => ({ confirmed, held, available: "0", spendable: false });
  const fenced = "Payouts cannot use this balance until the network's scanner catches up or a reorganisation is resolved.";
  const unknown = "Payouts cannot use this balance right now.";
  // Spendable, or no ledger row: nothing to say.
  assert.equal(notSpendableReason({ confirmed: "5", held: "0", spendable: true }, usdt, null), "");
  assert.equal(notSpendableReason(undefined, xrp, reserves), "");
  // Below what the treasury must keep, net of holds: native XRP and SOL only.
  assert.equal(notSpendableReason(unspendable("9.999999"), xrp, reserves), "Below the 10 XRP the treasury must keep.");
  assert.equal(notSpendableReason(unspendable("12", "3"), xrp, reserves), "Below the 10 XRP the treasury must keep.");
  assert.equal(notSpendableReason(unspendable("0"), xrp, reserves), "Below the 10 XRP the treasury must keep.");
  assert.equal(notSpendableReason(unspendable("0.0005"), sol, []), "Below the 0.00089088 SOL the treasury must keep.");
  assert.equal(notSpendableReason(unspendable("10"), xrp, reserves), fenced, "exactly the reserve is not below it");
  assert.equal(notSpendableReason(unspendable("5"), { ...xrp, standard: "xrpl_issued", symbol: "USD" }, reserves), fenced);
  // An XRPL reserve never read, and one this console could not read.
  assert.equal(notSpendableReason(unspendable("50"), xrp, []), "Waiting for the treasury's XRPL reserve to be read.");
  assert.equal(notSpendableReason(unspendable("50"), xrp, null), unknown);
  // Before the first confirmed movement.
  assert.equal(notSpendableReason(unspendable("0"), usdt, null), "Nothing confirmed to pay out.");
  // Money in the ledger: a network or reorganisation fence.
  assert.equal(notSpendableReason(unspendable("100"), usdt, null), fenced);
  assert.equal(notSpendableReason(unspendable("100", "100"), usdt, null), fenced, "all of it held is not nothing confirmed");
  // Holds above the confirmed balance, or figures that do not parse: no cause is claimed.
  assert.equal(notSpendableReason(unspendable("1", "2"), usdt, null), unknown);
  assert.equal(notSpendableReason(unspendable("0", "5"), usdt, null), unknown);
  assert.equal(notSpendableReason(unspendable("abc"), usdt, null), unknown);
});

test("a submission id is a fresh v4 uuid, with or without randomUUID", () => {
  const first = mintSubmissionId();
  const second = mintSubmissionId();
  assert.match(first, UUID_V4);
  assert.match(second, UUID_V4);
  assert.notEqual(first, second);

  const withoutRandomUUID = {
    getRandomValues: (array: Uint8Array<ArrayBuffer>) => globalThis.crypto.getRandomValues(array),
  };
  const fallback = mintSubmissionId(withoutRandomUUID);
  assert.match(fallback, UUID_V4);
  assert.notEqual(mintSubmissionId(withoutRandomUUID), fallback);
});

test("an own-address warning names the treasury or the customer, and nothing else warns", async () => {
  const { ownAddressOf, ownAddressWarning } = await import("./withdrawalForm.js");
  assert.equal(
    ownAddressWarning(ownAddressOf({ treasury: true, customer: "cust-1", chain_name: "Tron", network: "NILE" })),
    "This is the Tron Nile treasury.",
    "the treasury wins over a customer address that happens to match too",
  );
  assert.equal(
    ownAddressWarning(ownAddressOf({ treasury: false, customer: "cust-1042" })),
    "This is customer cust-1042’s deposit address.",
  );
  for (const row of [undefined, {}, { treasury: false, customer: null }, { treasury: "true", customer: "" }]) {
    assert.equal(ownAddressWarning(ownAddressOf(row)), "", JSON.stringify(row));
  }
});
