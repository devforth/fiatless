import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));

test("the SPA builds inside this checkout, not in the tmpdir every checkout on the host shares", async () => {
  const { admin } = await import("./index.js");
  assert.equal(admin.codeInjector.spaTmpPath(), path.join(here, ".adminforth", "spa_tmp"));
});

test("the head stores the dark theme where App.vue reads it, so a first load never paints light", async () => {
  const { admin } = await import("./index.js");
  const key = `af_${admin.config.customization.brandNameSlug}_theme`;
  const scripts = (admin.config.customization.customHeadItems ?? []).filter((item) => item.tagName === "script");
  assert.ok(scripts.some((item) => item.innerCode?.includes(`localStorage.setItem('${key}','dark')`)), `no head script stores ${key}`);
  const spa = (file: string) => readFileSync(path.join(here, "node_modules/adminforth/dist/spa/src", file), "utf8");
  assert.ok(spa("App.vue").includes("theme.value = window.localStorage.getItem(lsKey('theme')) || 'light';"), "App.vue reads the theme elsewhere");
  assert.ok(spa("utils/storageKey.ts").includes("return `af_${import.meta.env.VITE_ADMINFORTH_BRAND_SLUG}_${name}`;"), "the key format changed");
});
