import assert from "node:assert/strict";
import { existsSync, readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { assistantSettings } from "./assistant.js";
import { bundleConsole } from "./spaBundle.js";

const here = fileURLToPath(new URL("..", import.meta.url));

test("the SPA builds inside this checkout, not in the tmpdir every checkout on the host shares", async () => {
  const { admin } = await import("./index.js");
  assert.equal(admin.codeInjector.spaTmpPath(), path.join(here, ".adminforth", "spa_tmp"));
  // Served from where the image built it for this plugin set, outside the working copy a start rewrites.
  const set = assistantSettings(process.env) ? "assistant" : "console";
  assert.equal(admin.config.customization.spaServeDir, path.join(here, ".spa", set));
  // Whatever the working directory: adminforth bundle runs from src/.
  assert.equal(admin.config.customization.customComponentsDir, path.join(here, "custom"));
});

test("the head stores the dark theme where App.vue reads it, so a first load never paints light", async () => {
  const { admin } = await import("./index.js");
  const key = `af_${admin.config.customization.brandNameSlug}_theme`;
  const scripts = (admin.config.customization.customHeadItems ?? []).filter((item) => item.tagName === "script");
  assert.ok(
    scripts.some((item) => item.innerCode?.includes(`localStorage.setItem('${key}','dark')`)),
    `no head script stores ${key}`,
  );
  const spa = (file: string) => readFileSync(path.join(here, "node_modules/adminforth/dist/spa/src", file), "utf8");
  assert.ok(
    spa("App.vue").includes(
      "theme.value = document.documentElement.classList.contains('dark') ? 'dark' : window.localStorage.getItem(lsKey('theme')) || 'light';",
    ),
    "App.vue reads the theme elsewhere",
  );
  assert.ok(
    spa("utils/storageKey.ts").includes("return `af_${import.meta.env.VITE_ADMINFORTH_BRAND_SLUG}_${name}`;"),
    "the key format changed",
  );
});

// AdminForth bakes a page's meta into the SPA, so a mode there made mainnet's SPA another build than the one
// the image carried, and its start ran npm install. Pages read the mode at run time (deploymentMode.ts runtimeModeMeta).
test("the SPA is one build for both modes: no page carries the mode", async () => {
  const { admin } = await import("./index.js");
  for (const page of admin.config.customization.customPages ?? []) {
    const meta = typeof page.component === "string" ? {} : (page.component.meta ?? {});
    assert.ok(!("mode" in meta), `${page.path} bakes the mode into the SPA`);
  }
});

// A version at or above another, on the same major.
const holds = (version: string, floor: string) =>
  version.split(".")[0] === floor.split(".")[0] && version.localeCompare(floor, undefined, { numeric: true }) >= 0;
const nameOf = (spec: string) => (spec.indexOf("@", 1) > 0 ? spec.slice(0, spec.indexOf("@", 1)) : spec);
const versionOf = (spec: string) => spec.slice(nameOf(spec).length + 1);
const exact = (spec: string) => /^(@[^@/]+\/)?[^@/]+@\d+\.\d+\.\d+$/.test(spec);
const json = (file: string) => JSON.parse(readFileSync(path.join(here, file), "utf8"));

// One npm install takes the custom folder's packages, then each plugin's, and keeps a name's last exact spec
// (AdminForth review #19): a plugin's lock beats a custom pin, and any lock can move one of the SPA's own packages back.
test("no plugin's lock beats a custom pin, and no lock moves one of the SPA's own packages back", async () => {
  const { admin } = await import("./index.js");
  // How AdminForth reads each folder's SPA packages, the assistant's included whether or not this set loads it.
  const injector = admin.codeInjector as unknown as { packagesFromPnpm(dir: string): Promise<[string, string[]]> };
  const pins = (await injector.packagesFromPnpm(path.join(here, "custom")))[1];
  const folders: [string, string[]][] = [["custom", pins]];
  const plugins = path.join(here, "node_modules/@adminforth");
  for (const plugin of readdirSync(plugins)) {
    const custom = path.join(plugins, plugin, "dist/custom");
    if (existsSync(path.join(custom, "package.json")))
      folders.push([plugin, (await injector.packagesFromPnpm(custom))[1]]);
  }
  const spa = json("node_modules/adminforth/dist/spa/package-lock.json").packages;
  const compared: string[] = [];
  for (const [folder, specs] of folders) {
    for (const spec of specs) {
      const [name, pin] = [nameOf(spec), pins.find((pinned) => nameOf(pinned) === nameOf(spec))];
      assert.ok(pin === undefined || pin === spec, `${folder}'s lock names ${spec}, which beats the custom ${pin}`);
      if (!(name in spa[""].dependencies)) continue;
      compared.push(`${folder} ${name}`);
      const own: string = spa[`node_modules/${name}`].version;
      assert.ok(
        holds(versionOf(spec), own),
        `${folder}'s lock moves the SPA's own ${name} ${own} to ${versionOf(spec)}`,
      );
    }
  }
  assert.ok(compared.includes("agent dompurify") && compared.includes("custom vue-i18n"), `premise: ${compared}`);
});

test("AdminForth installs every SPA package at a version it names, and vue-i18n past its advisories", async () => {
  const { admin } = await import("./index.js");
  const { packages } = await (
    admin.codeInjector as unknown as { prepareSources(): Promise<{ packages: string[] }> }
  ).prepareSources();
  // It names an icon pack bare, at its newest; npm keeps an exact spec of the same name over it, in either order.
  assert.ok(packages.includes("@iconify-prerendered/vue-hugeicons"), `premise: ${packages}`);
  // Receive draws its QR with the SPA's qrcode, which only the two-factor plugin's package brings in.
  assert.ok(
    packages.some((spec) => /^qrcode@\d/.test(spec)),
    `Receive.vue imports qrcode, which the SPA no longer installs: ${packages}`,
  );
  for (const spec of packages) {
    assert.ok(
      exact(spec) || packages.some((other) => nameOf(other) === spec && exact(other)),
      `${spec} installs whatever is newest when the image builds`,
    );
  }
  const locked = json("custom/package-lock.json").packages;
  for (const [name, version] of Object.entries(json("custom/package.json").dependencies)) {
    assert.equal(
      version,
      locked[`node_modules/${name}`]?.version,
      `custom/package.json and its lock disagree on ${name}`,
    );
  }
  // The SPA's own lock holds vue-i18n 11.4.25: GHSA-c5hr-7299-fgvf (high, fixed in 11.4.26) and GHSA-5jxc-7cp4-pjfg.
  const i18n = packages.filter((spec) => nameOf(spec) === "vue-i18n" && exact(spec)).map(versionOf);
  assert.ok(
    i18n.length === 1 && holds(i18n[0], "11.4.27"),
    `the SPA installs vue-i18n ${i18n.join(", ") || "from its own lock"}, not one 11.x at or above 11.4.27`,
  );
});

test("a production start runs no npm: an SPA built for something else refuses to start instead of installing", async () => {
  const started = (environment: Record<string, string>) => {
    const injector = {
      ran: [] as string[],
      runPackageManagerShell: async ({ command }: { command: string }) => {
        injector.ran.push(command);
      },
    };
    const bundled: { hotReload: boolean }[] = [];
    // AdminForth's own path on a mismatch: install, then build.
    const admin = {
      codeInjector: injector,
      bundleNow: async (options: { hotReload: boolean; buildTime: boolean }) => {
        bundled.push(options);
        await injector.runPackageManagerShell({ command: "install --frozen-lockfile" });
      },
    };
    return { run: bundleConsole(admin, environment), injector, bundled };
  };
  const production = started({ NODE_ENV: "production" });
  await assert.rejects(production.run, /would run npm install --frozen-lockfile/);
  assert.deepEqual(production.injector.ran, []);
  const development = started({ NODE_ENV: "development" });
  await development.run;
  assert.deepEqual(
    [development.injector.ran, development.bundled],
    [["install --frozen-lockfile"], [{ hotReload: true, buildTime: false }]],
  );
  const index = readFileSync(path.join(here, "src", "index.ts"), "utf8");
  assert.ok(
    index.includes("await bundleConsole(admin, process.env);") && !index.includes(".bundleNow("),
    "index.ts bundles around the guard",
  );
});
