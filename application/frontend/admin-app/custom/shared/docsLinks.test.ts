import test from "node:test";
import assert from "node:assert/strict";

import { docsHref, docsParts } from "./docsLinks.js";
import { DEFAULT_DOCS_URL } from "./runbooks.js";

const SECTION = "/operate/alerts/payouts#payoutsoverthefeelimit";
const OWN = "https://docs.example.test/fiatless";

test("a docs address in a sentence becomes a link on the console's docs base, its punctuation left as text", () => {
  const text = `It goes out once the price falls (${DEFAULT_DOCS_URL}${SECTION}).`;
  assert.deepEqual(docsParts(text, OWN), [
    { text: "It goes out once the price falls (" },
    { text: `${OWN}${SECTION}`, href: `${OWN}${SECTION}` },
    { text: ")." },
  ]);
  // A base with a path keeps it, a trailing slash or not; the default base links where it is.
  assert.equal(docsHref(`${DEFAULT_DOCS_URL}${SECTION}`, `${OWN}/`), `${OWN}${SECTION}`);
  assert.equal(docsHref(`${DEFAULT_DOCS_URL}${SECTION}`, DEFAULT_DOCS_URL), `${DEFAULT_DOCS_URL}${SECTION}`);
  assert.equal(docsHref(DEFAULT_DOCS_URL, OWN), OWN);
  const many = docsParts(
    `see ${DEFAULT_DOCS_URL}/operate/incidents/halted-scanner and ${DEFAULT_DOCS_URL}/operate/run/backups-and-recovery#restoring-fiatless, step 2.`,
    OWN,
  );
  assert.deepEqual(
    many.map((part) => part.href ?? part.text),
    [
      "see ",
      `${OWN}/operate/incidents/halted-scanner`,
      " and ",
      `${OWN}/operate/run/backups-and-recovery#restoring-fiatless`,
      ", step 2.",
    ],
  );
});

test("an address that is not a page of the default docs site stays text", () => {
  for (const address of [
    "https://example.com/fiatless/operate/alerts",
    "http://fiatless.devforth.io/operate/alerts",
    "https://fiatless.devforth.iox/operate",
    "https://fiatless.devforth.io.example.com/operate",
    "https://other.devforth.io/operate",
    `${DEFAULT_DOCS_URL}:8443/operate`,
    `${DEFAULT_DOCS_URL}/operate/alerts:8080`,
    `${DEFAULT_DOCS_URL}/operate?next=https://example.com`,
  ]) {
    const text = `see ${address} now`;
    assert.deepEqual(docsParts(text, OWN), [{ text }], address);
    assert.equal(docsHref(address, OWN), null, address);
  }
  assert.deepEqual(docsParts("", OWN), [{ text: "" }]);
});

test("a reason that looks like markup stays text, and only its docs address links", () => {
  const markup = `<a href="javascript:alert(1)">x</a><img src=x onerror=alert(1)>`;
  assert.deepEqual(docsParts(markup, OWN), [{ text: markup }]);
  const quoted = `<a href="${DEFAULT_DOCS_URL}${SECTION}">here</a>`;
  assert.deepEqual(docsParts(quoted, OWN), [
    { text: '<a href="' },
    { text: `${OWN}${SECTION}`, href: `${OWN}${SECTION}` },
    { text: '">here</a>' },
  ]);
});

test("no text, an external_id that looks like an address included, makes a link off the docs base", () => {
  const climbs = [`${DEFAULT_DOCS_URL}/../x`, `${DEFAULT_DOCS_URL}/operate/../../x`, `${DEFAULT_DOCS_URL}/%2e%2e/x`];
  const foreign = [
    "https://fiatless.devforth.io.evil.example/",
    "javascript:alert(document.domain)",
    `${DEFAULT_DOCS_URL}@evil.example/x`,
    `${DEFAULT_DOCS_URL}/x:@evil.example`,
    `${DEFAULT_DOCS_URL}/operate?next=https://evil.example`,
    "https://evil.example/pay?id=1",
  ];
  for (const address of [...climbs, ...foreign]) {
    assert.equal(docsHref(address, OWN), null, address);
    const text = `Payout ${address} waits`;
    assert.deepEqual(docsParts(text, OWN), [{ text }], address);
  }
  // A doubled slash stays a path on the docs host.
  assert.equal(docsHref(`${DEFAULT_DOCS_URL}//evil.example`, OWN), `${OWN}//evil.example`);
  const external = `Payout ${foreign.join(" ")} ${climbs.join(" ")} ${DEFAULT_DOCS_URL}//evil.example (${DEFAULT_DOCS_URL}${SECTION}).`;
  // A base at a host's root leaves a dot segment nowhere to climb: whatever links, links inside the base.
  for (const docs of [OWN, `${OWN}/`, DEFAULT_DOCS_URL, "https://docs.example.test"]) {
    const base = docs.replace(/\/+$/, "");
    const root = new URL(`${base}/`);
    const links = docsParts(external, docs).flatMap((part) => (part.href === undefined ? [] : [part.href]));
    assert.ok(links.includes(`${base}${SECTION}`), `${docs}: ${links}`);
    for (const href of links) {
      const url = new URL(href);
      assert.ok(url.origin === root.origin && `${url.pathname}/`.startsWith(root.pathname), `${docs}: ${href}`);
    }
  }
});
