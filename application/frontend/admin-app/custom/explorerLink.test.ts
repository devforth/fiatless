import assert from "node:assert/strict";
import test from "node:test";

import { bytesToBase58, displayedHash, explorerTxUrl, hexToBytes } from "./explorerLink.js";

// A real Nile transaction, in the form public.wallet_transactions stores it.
const TRON_HASH = "0x6d2492f0d62747510c6791168bd7be780735bb589bd6c3653c6a35878fa199f4";
const BARE = TRON_HASH.slice(2);

test("each family gets the spelling its own explorer expects", () => {
  assert.equal(
    explorerTxUrl("https://nile.tronscan.org/#/transaction/{{tx_id}}", TRON_HASH, "tron"),
    `https://nile.tronscan.org/#/transaction/${BARE}`,
  );
  assert.equal(
    explorerTxUrl("https://etherscan.io/tx/{{tx_id}}", TRON_HASH, "ethereum"),
    `https://etherscan.io/tx/0x${BARE}`,
  );
  assert.equal(
    explorerTxUrl("https://bscscan.com/tx/{{tx_id}}", TRON_HASH, "bsc"),
    `https://bscscan.com/tx/0x${BARE}`,
  );
  assert.equal(
    explorerTxUrl("https://mempool.space/tx/{{tx_id}}", TRON_HASH, "bitcoin"),
    `https://mempool.space/tx/${BARE}`,
  );
  assert.equal(
    explorerTxUrl("https://livenet.xrpl.org/transactions/{{tx_id}}", TRON_HASH, "xrpl"),
    `https://livenet.xrpl.org/transactions/${BARE.toUpperCase()}`,
  );
  assert.ok(!explorerTxUrl("https://nile.tronscan.org/#/transaction/{{tx_id}}", TRON_HASH, "tron")!.includes("0x"));
});

test("base58 matches the published vectors", () => {
  // The Bitcoin wiki's base58 (no checksum) test vectors.
  assert.equal(bytesToBase58(hexToBytes("0x61")!), "2g");
  assert.equal(bytesToBase58(hexToBytes("0x626262")!), "a3gV");
  assert.equal(bytesToBase58(hexToBytes("0x516b6fcd0f")!), "ABnLTmg");
  assert.equal(bytesToBase58(hexToBytes("0x572e4794")!), "3EFU7m");
  assert.equal(bytesToBase58(hexToBytes("0x0000287fb4cd")!), "11233QC4");
  assert.equal(bytesToBase58(new Uint8Array([0])), "1");
  assert.equal(bytesToBase58(new Uint8Array([0, 0, 0])), "111");
});

test("a Solana signature becomes its base58 form, not its hex", () => {
  const signature = `0x${"ab".repeat(64)}`;
  const url = explorerTxUrl("https://solscan.io/tx/{{tx_id}}", signature, "solana");
  assert.ok(url);
  const encoded = url!.slice("https://solscan.io/tx/".length);
  assert.ok(!encoded.startsWith("0x"));
  assert.ok(encoded.length >= 43 && encoded.length <= 90, `unexpected length ${encoded.length}`);
  assert.equal(encoded, bytesToBase58(hexToBytes(signature)!));
  assert.ok(
    explorerTxUrl("https://solscan.io/tx/{{tx_id}}?cluster=devnet", signature, "solana")!.endsWith("?cluster=devnet"),
  );
});

test("a family this console does not know gets no link", () => {
  for (const code of ["dogecoin", "", "EVM", "Tron", "eth"]) {
    assert.equal(explorerTxUrl("https://example.com/tx/{{tx_id}}", TRON_HASH, code), null, code);
  }
});

test("a template that is not a safe absolute https URL gets no link", () => {
  const bad = [
    "javascript:alert(1)//{{tx_id}}",
    "http://tronscan.org/#/transaction/{{tx_id}}",
    "https://user:pass@tronscan.org/#/transaction/{{tx_id}}",
    "https://tronscan.org/#/transaction/",
    "not a url {{tx_id}}",
    "",
  ];
  for (const template of bad) {
    assert.equal(explorerTxUrl(template, TRON_HASH, "tron"), null, template);
  }
});

test("a hash that is not hex gets no link", () => {
  for (const hash of ["", "0x", "0xzz", "0xabc", "nonsense", null, undefined, 42]) {
    assert.equal(explorerTxUrl("https://solscan.io/tx/{{tx_id}}", hash, "solana"), null, String(hash));
  }
  assert.equal(explorerTxUrl("https://nile.tronscan.org/#/transaction/{{tx_id}}", "0x", "tron"), null);
});

test("hexToBytes refuses what it cannot decode exactly", () => {
  assert.equal(hexToBytes("0xabc"), null, "odd length");
  assert.equal(hexToBytes("0xgg"), null, "not hex");
  assert.equal(hexToBytes(""), null);
  assert.deepEqual([...hexToBytes("0x00ff10")!], [0, 255, 16]);
  assert.deepEqual([...hexToBytes("0xABCDEF")!], [...hexToBytes("0xabcdef")!]);
});

test("the cell prints the hash its own link was built with", () => {
  const cases: [string, string][] = [
    ["https://etherscan.io/tx/{{tx_id}}", `0x${BARE}`],
    ["https://mempool.space/tx/{{tx_id}}", BARE],
    ["https://nile.tronscan.org/#/transaction/{{tx_id}}", BARE],
    ["https://livenet.xrpl.org/transactions/{{tx_id}}", BARE.toUpperCase()],
  ];
  for (const [template, expected] of cases) {
    const chain = template.includes("etherscan")
      ? "ethereum"
      : template.includes("mempool")
        ? "bitcoin"
        : template.includes("tronscan")
          ? "tron"
          : "xrpl";
    const url = explorerTxUrl(template, TRON_HASH, chain)!;
    assert.equal(displayedHash(TRON_HASH, url), expected, template);
  }
  const solana = explorerTxUrl("https://solscan.io/tx/{{tx_id}}", TRON_HASH, "solana")!;
  assert.equal(displayedHash(TRON_HASH, solana), bytesToBase58(hexToBytes(TRON_HASH)!));
  assert.equal(displayedHash(TRON_HASH, ""), TRON_HASH);
  assert.equal(displayedHash(TRON_HASH, "https://example.test/tx/other"), TRON_HASH);
  assert.equal(displayedHash(null, solana), "");
});
