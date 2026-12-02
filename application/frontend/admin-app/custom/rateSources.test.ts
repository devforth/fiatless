import assert from "node:assert/strict";
import test from "node:test";
import { RATE_PROVIDERS, inputsFromRateSources, rateSourcesFromInputs } from "./rateSources.js";

test("rateSourcesFromInputs omits blank providers and forwards the rest untouched", () => {
  assert.deepEqual(
    rateSourcesFromInputs({
      kraken: "XXBTZUSD",
      bitfinex: "",
      bitstamp: " btcusd ",
      gemini: "",
      btse: "BTC-USD",
    }),
    { rate_sources: { kraken: "XXBTZUSD", bitstamp: " btcusd ", btse: "BTC-USD" } },
  );
  assert.deepEqual(rateSourcesFromInputs({}), { rate_sources: {} });
  assert.deepEqual(rateSourcesFromInputs({ kraken: "", gemini: "" }), { rate_sources: {} });
  assert.deepEqual(rateSourcesFromInputs({ Kraken: "XXBTZUSD" }), { rate_sources: { Kraken: "XXBTZUSD" } });
});

test("the form offers exactly the providers the backend implements", () => {
  assert.deepEqual(
    RATE_PROVIDERS.map((provider) => provider.name),
    ["kraken", "bitfinex", "bitstamp", "gemini", "btse"],
  );
  for (const provider of RATE_PROVIDERS) {
    assert.ok(provider.label.length > 0 && provider.example.length > 0, provider.name);
  }
});

test("the edit form starts from the stored mapping, one input a provider, and sends back what it was given", () => {
  const stored = { rate_sources: { kraken: "XXBTZUSD", btse: "BTC-USD", coinranking: "Qwsogvtv82FCd", gemini: 7 } };
  const inputs = inputsFromRateSources(stored);
  assert.deepEqual(inputs, { kraken: "XXBTZUSD", bitfinex: "", bitstamp: "", gemini: "", btse: "BTC-USD" });
  assert.deepEqual(rateSourcesFromInputs(inputs), { rate_sources: { kraken: "XXBTZUSD", btse: "BTC-USD" } });
  for (const empty of [undefined, null, {}, { rate_sources: null }, { rate_sources: ["kraken"] }, "kraken"]) {
    assert.deepEqual(Object.values(inputsFromRateSources(empty)), ["", "", "", "", ""], JSON.stringify(empty));
  }
});
