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
    "http://devforth.github.io/fiatless/operate/alerts",
    "https://devforth.github.io/fiatlessx/operate",
    "https://devforth.github.io/fiatless.example.com/operate",
    "https://devforth.github.io/other/operate",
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
