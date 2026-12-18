import { mountPage, settle } from "../standin/mount.js";
import { navigations } from "../standin/spa.js";

import assert from "node:assert/strict";
import test from "node:test";

import type { Column } from "../lib/chartMarks.js";

const day = (date: string, count: number): Column => ({
  date,
  lines: [`${count} moved`],
  marks: [
    {
      label: `${date}: ${count} moved`,
      href: count ? `/resource/payments?day=${date}` : "",
      hint: count ? `Open ${count} payments` : "No payments that day",
    },
  ],
});
const COLUMNS = [day("2026-12-13", 2), day("2026-12-14", 0), day("2026-12-15", 3)];
const mounted = () =>
  mountPage("components/ChartMarks.vue", { keys: [], props: { label: "Payments per day", columns: COLUMNS } });
const tabStops = (page: Awaited<ReturnType<typeof mounted>>) =>
  page.findAll("[data-cell]").filter((cell) => cell.attributes("tabindex") === "0");
const tipText = (page: Awaited<ReturnType<typeof mounted>>) => page.find(".s-tip").text();

test("a chart is one Tab stop, the newest day; focus shows a day's values and arrows walk the days", async () => {
  const page = await mounted();
  assert.equal(page.find('[role="group"]').attributes("aria-label"), "Payments per day");
  assert.deepEqual(
    tabStops(page).map((cell) => cell.attributes("data-cell")),
    ["2:0"],
  );
  assert.equal(page.find(".s-tip").exists(), false);

  await page.find('[data-cell="2:0"]').trigger("focus");
  assert.match(tipText(page), /2026-12-15.*3 moved.*Open 3 payments/s);

  await page.find('[role="group"]').trigger("keydown", { key: "ArrowLeft" });
  await settle();
  assert.deepEqual(
    tabStops(page).map((cell) => cell.attributes("data-cell")),
    ["1:0"],
  );
  assert.equal(document.activeElement?.getAttribute("data-cell"), "1:0");
  assert.match(tipText(page), /2026-12-14.*No payments that day/s);

  // Escape puts the tooltip away; leaving the chart does too.
  await page.find('[role="group"]').trigger("keydown", { key: "Escape" });
  assert.equal(page.find(".s-tip").exists(), false);
  await page.find('[data-cell="0:0"]').trigger("mouseenter");
  assert.match(tipText(page), /2026-12-13/);
  await page.find('[role="group"]').trigger("mouseleave");
  assert.equal(page.find(".s-tip").exists(), false);
});

test("new days put the tooltip away and keep one Tab stop, the newest day", async () => {
  const page = await mounted();
  await page.find('[data-cell="2:0"]').trigger("focus");
  assert.ok(page.find(".s-tip").exists());
  await page.setProps({ columns: COLUMNS.slice(0, 2) });
  assert.equal(page.find(".s-tip").exists(), false);
  assert.deepEqual(
    tabStops(page).map((cell) => cell.attributes("data-cell")),
    ["1:0"],
  );
});

test("a click opens the day's list in the console; a day with nothing behind it is no link", async () => {
  const page = await mounted();
  const live = page.find('[data-cell="2:0"]');
  assert.equal(live.element.tagName, "A");
  assert.equal(live.attributes("href"), "/admin/resource/payments?day=2026-12-15");
  await live.trigger("click", { button: 0 });
  assert.deepEqual(navigations, ["/resource/payments?day=2026-12-15"]);

  const dead = page.find('[data-cell="1:0"]');
  assert.equal(dead.element.tagName, "SPAN");
  assert.equal(dead.attributes("href"), undefined);
  assert.equal(dead.attributes("aria-label"), "2026-12-14: 0 moved");
  await dead.trigger("click", { button: 0 });
  assert.equal(navigations.length, 1);

  // A new tab is the browser's to open.
  await live.trigger("click", { button: 0, ctrlKey: true });
  assert.equal(navigations.length, 1);
});

test("on touch the first tap only shows the day, the second opens it", async () => {
  const page = await mounted();
  const live = page.find('[data-cell="0:0"]');
  await live.trigger("pointerdown", { pointerType: "touch" });
  await live.trigger("click", { button: 0 });
  assert.deepEqual(navigations, []);
  assert.match(tipText(page), /Open 2 payments/);
  assert.equal(page.find("a.s-tip-link").attributes("href"), "/admin/resource/payments?day=2026-12-13");
  await live.trigger("pointerdown", { pointerType: "touch" });
  await live.trigger("click", { button: 0 });
  assert.deepEqual(navigations, ["/resource/payments?day=2026-12-13"]);
});
