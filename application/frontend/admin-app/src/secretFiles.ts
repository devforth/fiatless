import { closeSync, constants, fstatSync, openSync, readFileSync } from "node:fs";

// A setting whose name ends in one of these holds a secret or an endpoint; the api lists the same (internal/config).
const SECRET_SUFFIXES = [
  "PASSWORD",
  "PASSPHRASE",
  "SECRET",
  "MNEMONIC",
  "API_KEY",
  "KEYS_JSON",
  "HMAC_KEY",
  "SIGNING_KEY",
  "TOKEN",
  "DSN",
  "_URL",
];

const MAX_SECRET_FILE = 64 * 1024;

// Opened without waiting (a FIFO waits for a writer) and read only as a regular file of at most 64 KiB: a FIFO or a
// device would hang startup or read without end. refused names what the path is instead.
function readSecretFile(path: string): { text: string; refused?: string } {
  const fd = openSync(path, constants.O_RDONLY | constants.O_NONBLOCK);
  try {
    const stat = fstatSync(fd);
    if (stat.isDirectory()) return { text: "", refused: "a directory" };
    if (stat.isFIFO()) return { text: "", refused: "a named pipe" };
    if (stat.isCharacterDevice() || stat.isBlockDevice()) return { text: "", refused: "a device" };
    if (!stat.isFile()) return { text: "", refused: "a socket or another special file" };
    if (stat.size > MAX_SECRET_FILE) return { text: "", refused: "a file larger than 64 KiB" };
    return { text: readFileSync(fd, "utf8") };
  } finally {
    closeSync(fd);
  }
}

// NAME_FILE names a file holding secret setting NAME, out of docker inspect; errors never show a path or value.
export function readSecretFiles(environment: Record<string, string | undefined>): void {
  for (const [key, path] of Object.entries(environment)) {
    const name = key.endsWith("_FILE") ? key.slice(0, -"_FILE".length) : "";
    if (!path || !SECRET_SUFFIXES.some((suffix) => name.endsWith(suffix))) continue;
    if (environment[name]) {
      throw new Error(
        `${name} and ${key} are both set: keep one; the file keeps the value out of the container's environment.`,
      );
    }
    let read: { text: string; refused?: string };
    try {
      read = readSecretFile(path);
    } catch (error: unknown) {
      const cause = (error as NodeJS.ErrnoException).code ?? "unreadable";
      throw new Error(
        `${key} names a file the console cannot read (${cause}): mount it into the admin container at that path, ` +
          `readable by the console's user, or set ${name} instead.`,
      );
    }
    if (read.refused) {
      throw new Error(
        `${key} names ${read.refused}: mount the file that holds ${name}'s value (a regular file of at most 64 KiB) ` +
          `at that path, or set ${name} instead.`,
      );
    }
    // A file written with echo ends in a line break the setting never had.
    const value = read.text.replace(/[\r\n]+$/, "");
    if (value === "") throw new Error(`${key} names an empty file: write ${name}'s value into it.`);
    environment[name] = value;
    delete environment[key];
  }
}

// Imported first by index.ts: modules read settings as they load (index.ts reads its runtime config).
readSecretFiles(process.env);
