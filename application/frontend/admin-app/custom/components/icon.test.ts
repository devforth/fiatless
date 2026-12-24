import { mountPage } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

test("an icon draws its named path at the asked size, hidden from a screen reader, in its parent's colour or its own style", async () => {
  const drawn = async (props: Record<string, unknown>) =>
    (await mountPage("components/Icon.vue", { keys: [], props })).find("svg");
  const plain = await drawn({ name: "check" });
  assert.equal(plain.find("path").attributes("d"), "M5 12.5l4.5 4.5L19 7.5");
  assert.equal(plain.attributes("aria-hidden"), "true");
  assert.equal(plain.attributes("stroke"), "currentColor");
  assert.deepEqual(
    [plain.attributes("width"), plain.attributes("height"), plain.attributes("stroke-width")],
    ["16", "16", "2"],
  );
  const own = await drawn({ name: "more", size: 20, width: 3, class: "flex-none", style: "color: red" });
  assert.deepEqual(
    [own.attributes("width"), own.attributes("height"), own.attributes("stroke-width")],
    ["20", "20", "3"],
  );
  assert.deepEqual([own.attributes("class"), own.attributes("style")], ["flex-none", "color: red;"]);
});
