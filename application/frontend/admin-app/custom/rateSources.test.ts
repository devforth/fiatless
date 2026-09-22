import assert from "node:assert/strict";
import test from "node:test";
import { RATE_PROVIDERS, rateSourcesFromInputs } from "./rateSources.js";

test("rateSourcesFromInputs omits blank providers and forwards the rest untouched", () => {
  assert.deepEqual(
    rateSourcesFromInputs({
      kraken: "XXBTZUSD",
      bitfinex: "",
      bitstamp: " btcusd ",
      gemini: "",
      coinranking: "Qwsogvtv82FCd",
    }),
    { rate_sources: { kraken: "XXBTZUSD", bitstamp: " btcusd ", coinranking: "Qwsogvtv82FCd" } },
  );
  assert.deepEqual(rateSourcesFromInputs({}), { rate_sources: {} });
  assert.deepEqual(rateSourcesFromInputs({ kraken: "", gemini: "" }), { rate_sources: {} });
  assert.deepEqual(rateSourcesFromInputs({ Kraken: "XXBTZUSD" }), { rate_sources: { Kraken: "XXBTZUSD" } });
});

test("the form offers exactly the providers the backend implements", () => {
  assert.deepEqual(
    RATE_PROVIDERS.map((provider) => provider.name),
    ["kraken", "bitfinex", "bitstamp", "gemini", "coinranking"],
  );
  for (const provider of RATE_PROVIDERS) {
    assert.ok(provider.label.length > 0 && provider.example.length > 0, provider.name);
  }
});
