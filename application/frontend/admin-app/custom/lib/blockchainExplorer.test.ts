import assert from "node:assert/strict";
import test from "node:test";
import { blockchainExplorer } from "./blockchainExplorer.js";

test("network explorer links retain their network and remove the transaction placeholder", () => {
  assert.equal(blockchainExplorer("https://mempool.space/signet/tx/{{tx_id}}")?.href, "https://mempool.space/signet/");
  assert.equal(
    blockchainExplorer("https://solscan.io/tx/{{tx_id}}?cluster=devnet")?.href,
    "https://solscan.io/?cluster=devnet",
  );
  assert.equal(
    blockchainExplorer("https://nile.tronscan.org/#/transaction/{{tx_id}}")?.href,
    "https://nile.tronscan.org/#/",
  );
  assert.equal(
    blockchainExplorer("https://testnet.xrpl.org/transactions/{{tx_id}}")?.href,
    "https://testnet.xrpl.org/",
  );
  for (const value of [
    "javascript:alert(1)",
    "http://example.com",
    "https://user:secret@example.com",
    "https://example.com/{{unknown}}",
    null,
  ]) {
    assert.equal(blockchainExplorer(value), null);
  }
});
