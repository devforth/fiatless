// Exact versions where AdminForth would install the newest (it names icon packs bare) or move the SPA backwards: the
// assistant's lock names marked 18.0.0 (GHSA-6v9c-7cg6-27q7, high) and DOMPurify 3.3.3, below the SPA's own 3.4.17;
// GHSA-hrxw-jjj6-2g2j (high) reaches every DOMPurify below 3.5.0, the SPA's own included, and GHSA-9qc3-h48f-7h96
// (high) the SPA's own vue-i18n 11.4.14 (fixed in 11.4.22).
export const SPA_PINS: Readonly<Record<string, string>> = {
  "@iconify-prerendered/vue-hugeicons": "0.28.1755079976",
  "@iconify-prerendered/vue-token": "0.28.1754901489",
  marked: "18.0.14",
  dompurify: "3.5.0",
  "vue-i18n": "11.4.23",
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
