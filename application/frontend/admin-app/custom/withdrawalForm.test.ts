import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  assetOptions,
  destinationTypeFor,
  errorMessageOf,
  FEE_POLICIES,
  mintSubmissionId,
  notSpendableReason,
  payableAmount,
  parseWithdrawalSubmission,
  readyToPayOut,
  SOLANA_RENT_EXEMPT_MINIMUM,
  toCreateWithdrawalRequest,
  treasuryFloor,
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

test("available to pay out is the lower of ledger and treasury, exactly, and unknown is never zero", () => {
  const treasury = (confirmed_amount: unknown, history_complete: unknown = true) => ({ confirmed_amount, history_complete });
  const ledger = (available: unknown) => ({ available, held: "0" });
  // The ledger is lower.
  assert.equal(payableAmount(ledger("5"), treasury("12.5"), true, []), "5");
  // The treasury is lower: ledger money still on deposit addresses cannot be sent yet.
  assert.equal(payableAmount(ledger("12.5"), treasury("5.25"), true, []), "5.25");
  assert.equal(payableAmount(ledger("7"), treasury("7.000"), true, []), "7");
  assert.equal(
    payableAmount(ledger("1.000000000000000001"), treasury("1.000000000000000002"), true, []),
    "1.000000000000000001",
  );
  assert.equal(
    payableAmount(ledger("1.000000000000000002"), treasury("1.000000000000000001"), true, []),
    "1.000000000000000001",
  );
  assert.equal(payableAmount(ledger("0"), treasury("3"), true, []), "0");
  // Unknown on either side is unknown, not 0 and not the other side's figure.
  assert.equal(payableAmount(null, treasury("3"), true, []), null);
  assert.equal(payableAmount(ledger("3"), null, true, []), null);
  assert.equal(payableAmount(ledger(null), treasury("3"), true, []), null);
  assert.equal(payableAmount({ available: "3" }, treasury("3"), true, []), null, "no held figure");
  assert.equal(payableAmount(ledger("3"), treasury(null), true, []), null);
  assert.equal(payableAmount(ledger("3"), treasury("3", false), true, []), null);
  assert.equal(payableAmount(ledger("3"), treasury("3", null), true, []), null);
  assert.equal(payableAmount(ledger("3"), treasury("3"), false, []), null, "no successful scan");
  assert.equal(payableAmount(ledger("abc"), treasury("3"), true, []), null);
});

test("the treasury side keeps the XRPL reserve and Solana's rent-exempt minimum, as the payout gates do", () => {
  const xrp = (confirmed_amount: string) => ({ blockchain_id: "n-xrpl", chain_code: "xrpl", standard: "native", confirmed_amount, history_complete: true });
  const sol = (confirmed_amount: string) => ({ blockchain_id: "n-sol", chain_code: "solana", standard: "native", confirmed_amount, history_complete: true });
  const reserves = [{ blockchain_id: "n-xrpl", reserve: "10.000000" }];
  // The skeptic's reproduction: 290 in the ledger against 100 XRP held above a 10 XRP reserve.
  assert.equal(payableAmount({ available: "290", held: "0" }, xrp("100"), true, reserves), "90");
  assert.equal(payableAmount({ available: "4.99910912", held: "0" }, sol("1"), true, []), "0.99910912");
  // The ledger side already leaves the floor out; it is not taken twice.
  assert.equal(payableAmount({ available: "90", held: "0" }, xrp("1000"), true, reserves), "90");
  // A treasury at or below its floor has nothing to pay out, never a negative figure.
  assert.equal(payableAmount({ available: "5", held: "0" }, xrp("10"), true, reserves), "0");
  assert.equal(payableAmount({ available: "5", held: "0" }, sol("0.0005"), true, []), "0");
  // An XRPL reserve never observed, unreadable, or another network's is unknown, never zero.
  assert.equal(payableAmount({ available: "290", held: "0" }, xrp("100"), true, []), null);
  assert.equal(payableAmount({ available: "290", held: "0" }, xrp("100"), true, null), null);
  assert.equal(payableAmount({ available: "290", held: "0" }, xrp("100"), true, [{ blockchain_id: "other", reserve: "1" }]), null);
  // Unless the ledger has nothing to give: then nothing can go, whatever the treasury holds.
  assert.equal(payableAmount({ available: "0", held: "0" }, xrp("100"), true, null), "0");
  assert.equal(payableAmount({ available: "0", held: "0" }, { ...xrp("100"), history_complete: false }, false, null), "0");
  assert.equal(payableAmount({ available: "0", held: "0" }, null, true, null), "0");
  // The floor is the native asset's alone.
  assert.equal(payableAmount({ available: "290", held: "0" }, { ...xrp("100"), standard: "xrpl_issued" }, true, null), "100");
  assert.equal(payableAmount({ available: "290", held: "0" }, { ...sol("1"), standard: "solana_spl" }, true, []), "1");
  assert.equal(payableAmount({ available: "290", held: "0" }, { ...sol("1"), chain_code: "tron" }, true, []), "1");
  assert.equal(treasuryFloor({ blockchain_id: "n-sol", chain_code: "solana", standard: "native" }, null), SOLANA_RENT_EXEMPT_MINIMUM);
});

test("payouts in progress come off the treasury side too", () => {
  // Their holds already left the ledger's available, but their coins stay at the treasury until they confirm.
  const trx = { blockchain_id: "n-tron", chain_code: "tron", standard: "native", confirmed_amount: "90", history_complete: true };
  assert.equal(payableAmount({ available: "240", held: "50" }, trx, true, []), "40");
  assert.equal(payableAmount({ available: "240", held: "95" }, trx, true, []), "0");
  const xrp = { ...trx, blockchain_id: "n-xrpl", chain_code: "xrpl", confirmed_amount: "100" };
  assert.equal(payableAmount({ available: "240", held: "50" }, xrp, true, [{ blockchain_id: "n-xrpl", reserve: "10" }]), "40");
  assert.equal(readyToPayOut("240", "50", "90", "0"), "40");
  assert.equal(readyToPayOut("30", "50", "90", "0"), "30");
});

test("the payout form does not call every held-back balance blocked", () => {
  const form = readFileSync(new URL("./NewWithdrawal.vue", import.meta.url), "utf8");
  assert.equal(/payouts are blocked/i.test(form), false, "NewWithdrawal.vue says 'payouts are blocked' whatever the reason");
  assert.ok(/notSpendableReason\(ledger, option, reserves\)/.test(form), "the line does not come from notSpendableReason with the reserves");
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
    "This is the Tron NILE treasury. Only the fee would leave it.",
    "the treasury wins over a customer address that happens to match too",
  );
  assert.equal(
    ownAddressWarning(ownAddressOf({ treasury: false, customer: "cust-1042" })),
    "This is the deposit address of customer cust-1042. Their system may count it as a payment.",
  );
  for (const row of [undefined, {}, { treasury: false, customer: null }, { treasury: "true", customer: "" }]) {
    assert.equal(ownAddressWarning(ownAddressOf(row)), "", JSON.stringify(row));
  }
});
