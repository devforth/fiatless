import assert from "node:assert/strict";
import { existsSync, readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { assistantSettings } from "./assistant.js";
import { SPA_OWN_PINS, SPA_PINS, bundleConsole, pinSpaPackages } from "./spaBundle.js";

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
    spa("App.vue").includes("theme.value = window.localStorage.getItem(lsKey('theme')) || 'light';"),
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

// A pin at or above the version it replaces, on the same major.
const holds = (pin: string, version: string) =>
  pin.split(".")[0] === version.split(".")[0] && pin.localeCompare(version, undefined, { numeric: true }) >= 0;

test("no pin moves a plugin's own locked version back: the chat keeps the marked and DOMPurify its lock names", async () => {
  const { admin } = await import("./index.js");
  // How AdminForth reads each plugin's SPA packages, the assistant's included whether or not this set loads it.
  const injector = admin.codeInjector as unknown as { packagesFromPnpm(dir: string): Promise<[string, string[]]> };
  const plugins = path.join(here, "node_modules/@adminforth");
  const compared: string[] = [];
  for (const plugin of readdirSync(plugins)) {
    const custom = path.join(plugins, plugin, "dist/custom");
    if (!existsSync(path.join(custom, "package.json"))) continue;
    for (const spec of (await injector.packagesFromPnpm(custom))[1]) {
      const at = spec.indexOf("@", 1);
      const [name, version] = [spec.slice(0, at), spec.slice(at + 1)];
      if (!SPA_PINS[name]) continue;
      compared.push(`${plugin} ${name}`);
      assert.ok(
        holds(SPA_PINS[name], version),
        `the pin ${SPA_PINS[name]} moves ${plugin}'s own ${name} ${version} back`,
      );
    }
  }
  assert.ok(compared.includes("agent marked") && compared.includes("agent dompurify"), `premise: ${compared}`);
});

test("AdminForth installs no package whose version it does not name, and raises the SPA's own DOMPurify and vue-i18n in every build", async () => {
  const { admin } = await import("./index.js");
  const { packages } = await (
    admin.codeInjector as unknown as { prepareSources(): Promise<{ packages: string[] }> }
  ).prepareSources();
  assert.ok(
    packages.some((spec) => spec.startsWith("@iconify-prerendered/vue-hugeicons")),
    `premise: ${packages}`,
  );
  // Receive draws its QR with the SPA's qrcode, which only the two-factor plugin's package brings in.
  assert.ok(
    packages.some((spec) => /^qrcode@\d/.test(spec)),
    `Receive.vue imports qrcode, which the SPA no longer installs: ${packages}`,
  );
  for (const spec of packages) {
    assert.match(
      spec,
      /^(@[^@/]+\/)?[^@/]+@\d+\.\d+\.\d+$/,
      `${spec} installs whatever is newest when the image builds`,
    );
  }
  const lock = JSON.parse(readFileSync(path.join(here, "node_modules/adminforth/dist/spa/package-lock.json"), "utf8"));
  for (const name of SPA_OWN_PINS) {
    const own: string = lock.packages[`node_modules/${name}`].version;
    assert.ok(
      holds(SPA_PINS[name], own),
      `the pin ${SPA_PINS[name]} moves the SPA's own ${name} ${own} back, or off its major`,
    );
    assert.ok(
      packages.includes(`${name}@${SPA_PINS[name]}`),
      `this plugin set ships the SPA's own ${name} ${own}: ${packages}`,
    );
  }

  const bare = { prepareSources: async () => ({ hash: "h", icons: [], packages: ["qrcode@1.5.4"] }) };
  pinSpaPackages({ codeInjector: bare });
  assert.deepEqual((await bare.prepareSources()).packages, [
    "qrcode@1.5.4",
    `dompurify@${SPA_PINS.dompurify}`,
    `vue-i18n@${SPA_PINS["vue-i18n"]}`,
  ]);

  const injector = {
    prepareSources: async () => ({
      hash: "h",
      icons: [],
      packages: ["marked@18.0.0", "dompurify@3.3.3", "qrcode@1.5.4", "@iconify-prerendered/vue-token"],
    }),
  };
  pinSpaPackages({ codeInjector: injector });
  assert.deepEqual((await injector.prepareSources()).packages, [
    `marked@${SPA_PINS.marked}`,
    `dompurify@${SPA_PINS.dompurify}`,
    "qrcode@1.5.4",
    `@iconify-prerendered/vue-token@${SPA_PINS["@iconify-prerendered/vue-token"]}`,
    `vue-i18n@${SPA_PINS["vue-i18n"]}`,
  ]);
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
