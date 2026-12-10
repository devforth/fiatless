// Exact versions where AdminForth would install the newest (it names icon packs bare) or one with an advisory: the SPA's
// own vue-i18n 11.4.25 is below 11.4.27 (GHSA-c5hr-7299-fgvf, high; GHSA-5jxc-7cp4-pjfg). Never below what a plugin's or
// the SPA's own lock names (spaBuild.test.ts).
export const SPA_PINS: Readonly<Record<string, string>> = {
  "@iconify-prerendered/vue-hugeicons": "0.28.1755079976",
  "@iconify-prerendered/vue-token": "0.28.1754901489",
  marked: "18.4.0",
  dompurify: "3.5.1",
  "vue-i18n": "11.4.27",
};
// The SPA's own dependencies among the pins: every build installs these, whether or not a plugin names them.
export const SPA_OWN_PINS = ["dompurify", "vue-i18n"] as const;

type SpaInjector = {
  prepareSources(): Promise<{ hash: string; icons: string[]; packages: string[] }>;
  runPackageManagerShell(options: { command: string; cwd: string }): Promise<void>;
};
type BundlingAdmin = {
  codeInjector: unknown;
  bundleNow(options: { hotReload: boolean; buildTime: boolean }): Promise<void>;
};

const nameOf = (spec: string) => (spec.indexOf("@", 1) > 0 ? spec.slice(0, spec.indexOf("@", 1)) : spec);

export function pinSpaPackages(admin: Pick<BundlingAdmin, "codeInjector">): void {
  const injector = admin.codeInjector as SpaInjector;
  const prepare = injector.prepareSources.bind(injector);
  injector.prepareSources = async () => {
    const dependencies = await prepare();
    const pinned = (spec: string) => (SPA_PINS[nameOf(spec)] ? `${nameOf(spec)}@${SPA_PINS[nameOf(spec)]}` : spec);
    const packages = dependencies.packages.map(pinned);
    for (const name of SPA_OWN_PINS) {
      if (!packages.some((spec) => nameOf(spec) === name)) packages.push(`${name}@${SPA_PINS[name]}`);
    }
    return { ...dependencies, packages };
  };
}

// The image carries the SPA built (Dockerfile), so a production start runs no npm: a mismatch refuses, never installs.
export async function bundleConsole(
  admin: BundlingAdmin,
  environment: Readonly<Record<string, string | undefined>>,
): Promise<void> {
  if (environment.NODE_ENV === "production") {
    (admin.codeInjector as SpaInjector).runPackageManagerShell = async ({ command }) => {
      throw new Error(
        `the console's SPA was not built for this configuration, so starting would run npm ${command}: run the image ` +
          "as built (it holds the SPA with and without the assistant), or npm run bundle in a checkout first.",
      );
    };
  }
  await admin.bundleNow({ hotReload: environment.NODE_ENV === "development", buildTime: false });
}
