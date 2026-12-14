type SpaInjector = {
  runPackageManagerShell(options: { command: string; cwd: string }): Promise<void>;
};
type BundlingAdmin = {
  codeInjector: unknown;
  bundleNow(options: { hotReload: boolean; buildTime: boolean }): Promise<void>;
};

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
