import { readFileSync } from "node:fs";

// The release contract's secret and endpoint name shapes, as the api reads them (internal/config).
const SECRET_SUFFIXES = [
  "PASSWORD", "PASSPHRASE", "SECRET", "MNEMONIC", "API_KEY", "KEYS_JSON", "HMAC_KEY", "SIGNING_KEY", "TOKEN", "DSN",
  "_URL",
];

// NAME_FILE names a file holding secret setting NAME, out of docker inspect; errors never show a path or value.
export function readSecretFiles(environment: Record<string, string | undefined>): void {
  for (const [key, path] of Object.entries(environment)) {
    const name = key.endsWith("_FILE") ? key.slice(0, -"_FILE".length) : "";
    if (!path || !SECRET_SUFFIXES.some((suffix) => name.endsWith(suffix))) continue;
    if (environment[name]) {
      throw new Error(`${name} and ${key} are both set: keep one; the file keeps the value out of the container's environment.`);
    }
    let value: string;
    try {
      // A file written with echo ends in a line break the setting never had.
      value = readFileSync(path, "utf8").replace(/[\r\n]+$/, "");
    } catch (error: unknown) {
      const cause = (error as NodeJS.ErrnoException).code ?? "unreadable";
      throw new Error(
        `${key} names a file the console cannot read (${cause}): mount it into the admin container at that path, ` +
          `readable by the console's user, or set ${name} instead.`,
      );
    }
    if (value === "") throw new Error(`${key} names an empty file: write ${name}'s value into it.`);
    environment[name] = value;
    delete environment[key];
  }
}

// Imported first by index.ts: modules read settings as they load (api/fiatless.ts reads FIATLESS_BASE_URL).
readSecretFiles(process.env);
