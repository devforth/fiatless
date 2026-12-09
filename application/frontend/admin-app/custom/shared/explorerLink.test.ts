import assert from "node:assert/strict";
import test from "node:test";

import { explorerTxUrl } from "./explorerLink.js";

// Each network's hash as the backend stores it, which is how that network's explorer names it.
const TRON_HASH = "6d2492f0d62747510c6791168bd7be780735bb589bd6c3653c6a35878fa199f4";
const EVM_HASH = `0x${TRON_HASH}`;
const XRPL_HASH = TRON_HASH.toUpperCase();
const SOLANA_SIGNATURE = "2Ana1pUpv2ZbMVkwF5FXapYeBEjdxDatLn7nvJkhgTSXbs59SyZSx866bXirPgj8QQVB57uxHJBG1YFvkRbFj4T";

test("each network's stored hash goes into its explorer's link as it is", () => {
  for (const [template, hash] of [
    ["https://nile.tronscan.org/#/transaction/{{tx_id}}", TRON_HASH],
    ["https://etherscan.io/tx/{{tx_id}}", EVM_HASH],
    ["https://mempool.space/tx/{{tx_id}}", TRON_HASH],
    ["https://livenet.xrpl.org/transactions/{{tx_id}}", XRPL_HASH],
    ["https://polygonscan.com/tx/{{tx_id}}", EVM_HASH],
  ]) {
    assert.equal(explorerTxUrl(template, hash), template.replace("{{tx_id}}", hash), template);
  }
});

test("a base58 Solana signature gets its explorer link", () => {
  assert.equal(
    explorerTxUrl("https://solscan.io/tx/{{tx_id}}?cluster=devnet", SOLANA_SIGNATURE),
    `https://solscan.io/tx/${SOLANA_SIGNATURE}?cluster=devnet`,
  );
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
    assert.equal(explorerTxUrl(template, TRON_HASH), null, template);
  }
});

test("a hash no network spells gets no link", () => {
  for (const hash of ["", "0x zz", "../admin", "a?b=c", "abc#def", null, undefined, 42]) {
    assert.equal(explorerTxUrl("https://solscan.io/tx/{{tx_id}}", hash), null, String(hash));
  }
});
