import assert from "node:assert/strict";
import { readFile, readdir } from "node:fs/promises";
import test from "node:test";
import { logSafe, reasonOf } from "./logSafe.js";

test("a log line keeps printable text and escapes what would drive a terminal or split the line", () => {
  const printable = 'payout 7 \u{E9} \u{65E5}\u{672C} \u{1F600} \\ "quoted" \u{A0}\u{AE}';
  assert.equal(logSafe(printable), printable);
  assert.equal(
    logSafe(
      "\u{0}\u{1B}[2K\r\n\t\u{7F}\u{80}\u{9B}31m \u{61C}\u{200E}\u{200F} \u{202A}\u{202E}derorf\u{202C} \u{2066}\u{2069} a\u{2028}b\u{2029}c \u{D800}x\u{DFFF}",
    ),
    "\\u0000\\u001b[2K\\u000d\\u000a\\u0009\\u007f\\u0080\\u009b31m \\u061c\\u200e\\u200f \\u202a\\u202ederorf\\u202c \\u2066\\u2069 a\\u2028b\\u2029c \\ud800x\\udfff",
  );
});

test("an error's reason is its message, or the thrown value, escaped", () => {
  const quoted = 'invalid input syntax for type uuid: "‮x\n2026-12-16T00:00:00Z INFO forged"';
  assert.equal(reasonOf(new Error(quoted)), logSafe(quoted));
  assert.equal(reasonOf("refused "), "refused\\u2028");
  assert.equal(reasonOf(7), "7");
});

// A driver or the api quotes the value a request sent, so an error's text reaches a log line only escaped.
test("no log line of the console server prints an error's text raw", async () => {
  const src = new URL("./", import.meta.url);
  const raw: string[] = [];
  for (const file of await readdir(src, { recursive: true })) {
    if (!file.endsWith(".ts") || /\.(?:test|e2e)\.ts$/.test(file)) continue;
    const source = await readFile(new URL(file, src), "utf8");
    for (const [call, args] of source.matchAll(/\b(?:console|log)\.(?:log|error|warn|info|debug)\(([\s\S]*?)\);/g)) {
      const printsError = /\.message\b|String\((?:error|cause)\)|\$\{(?:error|cause|message|reason)\}|\.error\}/.test(
        args,
      );
      if (printsError && !/\b(?:reasonOf|logSafe)\(/.test(args)) raw.push(`${file}: ${call}`);
    }
  }
  assert.deepEqual(raw, []);
});
