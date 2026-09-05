import assert from "node:assert/strict";
import test from "node:test";

import { CHAIN_LOGO_ROUTE, chainLogoFileName, chainLogoSrc } from "./chainLogo.js";

test("a stored logo_url becomes a same-origin console route", () => {
  assert.equal(chainLogoSrc("/static/trx.svg"), `${CHAIN_LOGO_ROUTE}trx.svg`);
  assert.equal(chainLogoSrc("/static/usd-coin_2.png"), `${CHAIN_LOGO_ROUTE}usd-coin_2.png`);
  // The route handler holds the bare segment; both spellings ask one question.
  assert.equal(chainLogoFileName("trx.svg"), "trx.svg");
  assert.equal(chainLogoFileName("/static/trx.svg"), "trx.svg");
  // Never a deployment-internal host the browser cannot resolve.
  assert.ok(!chainLogoSrc("/static/trx.svg").includes("://"));
});

test("a file name that could leave /static/ is refused", () => {
  for (const attempt of [
    "/static/../../../etc/passwd",
    "../secret.svg",
    "/static/../config.png",
    "/static/nested/dir/trx.svg",
    "/static/.svg",
    "//evil.example.com/logo.svg",
    "https://evil.example.com/logo.svg",
    "/static/trx.svg?x=1",
    "/static/trx.svg#f",
    "/static/trx.SVG",
    "/static/trx.svg\n",
    "/static/trx.js",
    "/static/trx",
    "javascript:alert(1)",
    "data:image/svg+xml,<svg/>",
    "",
    " ",
  ]) {
    assert.equal(chainLogoFileName(attempt), null, `accepted ${JSON.stringify(attempt)}`);
    assert.equal(chainLogoSrc(attempt), "", `rendered ${JSON.stringify(attempt)}`);
  }
});

test("a logo_url that is not a string yields the lettered fallback", () => {
  for (const value of [null, undefined, 42, {}, ["/static/trx.svg"]]) {
    assert.equal(chainLogoFileName(value), null);
    assert.equal(chainLogoSrc(value), "");
  }
});
