import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";

const source = (file: string) => readFileSync(new URL(`./${file}`, import.meta.url), "utf8");

// Vue reads an absent boolean prop as false, never undefined: a door is a button unless its caller asks for a switch.
test("a reason door is a button unless its caller asks for a switch, and every switch says so", () => {
  const door = source("ReasonDoor.vue");
  assert.match(door, /<button v-if="as !== 'switch'" type="button" class="s-btn"/);
  assert.doesNotMatch(door, /switchOn === undefined/);
  const uses = readdirSync(new URL(".", import.meta.url)).filter((file) => file.endsWith(".vue") && file !== "ReasonDoor.vue")
    .flatMap((file) => (source(file).match(/<ReasonDoor\b[^>]*>/g) ?? []).map((tag) => ({ file, tag })));
  assert.ok(uses.length >= 4, `found ${uses.length} reason doors`);
  for (const { file, tag } of uses) {
    assert.equal(/:switch-on=/.test(tag), /\bas="switch"/.test(tag), `${file}: ${tag.slice(0, 80)}`);
  }
  const shapes = Object.fromEntries(uses.map(({ file, tag }) => [file, /\bas="switch"/.test(tag)]));
  assert.deepEqual(shapes, { "AssetsPanel.vue": true, "NetworkDetail.vue": false, "Payouts.vue": true, "WithdrawalDetail.vue": false });
});
