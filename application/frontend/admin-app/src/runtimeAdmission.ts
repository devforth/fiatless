import { readFileSync } from "node:fs";
import { DEFAULT_DOCS_URL } from "../custom/shared/runbooks.js";

export type AdminRuntimeMode = "testnet" | "mainnet";

export interface AdminRuntimeEnvironment {
  readonly DATABASE_URL?: string;
  readonly MODE?: string;
  readonly ADMINFORTH_SECRET?: string;
  readonly NODE_ENV?: string;
  readonly FIATLESS_BASE_URL?: string;
  readonly FIATLESS_API_KEY?: string;
  readonly CONSOLE_DOCS_URL?: string;
  readonly CONSOLE_PUBLIC_ORIGIN?: string;
}

// .env.local.example's value: only a development console may sign its cookies with it.
export const EXAMPLE_SESSION_SECRET = "replace-with-a-generated-secret-not-this-example";

/** The api the console's routes call, and the service key only this server holds (empty: every call answers 503). */
export type BackendConfig = { readonly url: string; readonly key: string };

// A development console finds the api where `go run` serves it.
export const DEVELOPMENT_BACKEND_URL = "http://localhost:8080";

export { DEFAULT_DOCS_URL };

export const CONSOLE_PORT = 3500;

// Where a browser on the console's own host reaches it.
export const DEFAULT_PUBLIC_ORIGIN = `http://localhost:${CONSOLE_PORT}`;

/** Every setting the console's server reads, checked once at start. */
export interface AdminRuntimeConfig {
  readonly databaseUrl: string;
  readonly mode: AdminRuntimeMode;
  readonly backend: BackendConfig;
  readonly port: number;
  /** Where operator links point: the runbooks are under it. */
  readonly docsUrl: string;
  /** Where browsers and AI clients reach the console: the MCP and OAuth URLs are built from it. */
  readonly publicOrigin: string;
}

// Each names the rule DATABASE_URL broke, never the URL: it holds the password.
export const DATABASE_URL_RULES = {
  url: "DATABASE_URL is not a URL: give postgresql://fiatless_admin:<password>@<host>/<database>?sslmode=verify-full.",
  scheme: "DATABASE_URL must be a postgresql:// URL.",
  role: "DATABASE_URL must sign in as fiatless_admin, the console's own role, with no user= parameter.",
  tls: "DATABASE_URL must carry sslmode=verify-full once, in lowercase, unless host= names a unix socket directory.",
} as const;

// AdminForth only checks that ADMINFORTH_SECRET is non-empty, yet it signs the session cookie on every network.
const SECRET_MINIMUM_LENGTH = 32;
const SECRET_MINIMUM_DISTINCT_CHARACTERS = 12;
const SECRET_PLACEHOLDER_MARKERS = [
  "change",
  "development",
  "example",
  "fiatless",
  "insecure",
  "local",
  "notforproduction",
  "placeholder",
  "sample",
  "secretsecret",
  "test",
  "todo",
];

function assertStrongSessionSecret(secret: string | undefined, nodeEnv: string | undefined): void {
  if (secret === undefined || secret.trim() === "") {
    throw new Error("ADMINFORTH_SECRET is required.");
  }
  if (secret !== secret.trim()) {
    throw new Error("ADMINFORTH_SECRET must not have leading or trailing whitespace.");
  }
  if (secret === EXAMPLE_SESSION_SECRET) {
    if (nodeEnv === "development") return;
    throw new Error(
      "ADMINFORTH_SECRET is .env.local.example's placeholder, which only a development console may use: " +
        "set a generated one (openssl rand -hex 32).",
    );
  }
  if ([...secret].length < SECRET_MINIMUM_LENGTH) {
    throw new Error(`ADMINFORTH_SECRET must be at least ${SECRET_MINIMUM_LENGTH} characters.`);
  }

  const normalized = secret.toLowerCase().replace(/[^a-z0-9]/g, "");
  if (SECRET_PLACEHOLDER_MARKERS.some((marker) => normalized.includes(marker))) {
    throw new Error("ADMINFORTH_SECRET looks like a placeholder; use a unique generated secret.");
  }
  if (new Set(secret).size < SECRET_MINIMUM_DISTINCT_CHARACTERS) {
    throw new Error("ADMINFORTH_SECRET has too little variety to be a generated secret.");
  }
}

export function readAdminRuntimeConfig(environment: AdminRuntimeEnvironment): AdminRuntimeConfig {
  const mode = environment.MODE;
  if (mode !== "testnet" && mode !== "mainnet") {
    throw new Error("MODE must be exactly testnet or mainnet.");
  }
  // The secret is read here to be refused, not returned; AdminForth reads it itself.
  assertStrongSessionSecret(environment.ADMINFORTH_SECRET, environment.NODE_ENV);

  const databaseUrl = environment.DATABASE_URL;
  if (!databaseUrl) {
    throw new Error("DATABASE_URL is required.");
  }

  let url: URL;
  let username: string;
  try {
    url = new URL(databaseUrl);
    username = decodeURIComponent(url.username);
  } catch {
    throw new Error(DATABASE_URL_RULES.url);
  }
  const query = [...url.searchParams.entries()];
  const userOverrides = query.filter(([key]) => key.toLowerCase() === "user");
  const sslModes = query.filter(([key]) => key.toLowerCase() === "sslmode");
  const rootCerts = query.filter(([key]) => key.toLowerCase() === "sslrootcert");
  const hosts = query.filter(([key]) => key.toLowerCase() === "host");
  // node-postgres takes host=<directory> as a unix socket, which never leaves the host and needs no TLS.
  const socket = hosts.length === 1 && hosts[0][0] === "host" && hosts[0][1].startsWith("/");

  if (url.protocol !== "postgres:" && url.protocol !== "postgresql:") throw new Error(DATABASE_URL_RULES.scheme);
  if (username !== "fiatless_admin" || userOverrides.length !== 0) throw new Error(DATABASE_URL_RULES.role);
  if (!socket && (sslModes.length !== 1 || sslModes[0][0] !== "sslmode" || sslModes[0][1] !== "verify-full")) {
    throw new Error(DATABASE_URL_RULES.tls);
  }
  if (rootCerts.length > 0) assertDatabaseCA(rootCerts);

  return {
    databaseUrl,
    mode,
    backend: backendOf(environment),
    port: CONSOLE_PORT,
    docsUrl: httpUrl("CONSOLE_DOCS_URL", environment.CONSOLE_DOCS_URL?.trim() || DEFAULT_DOCS_URL).replace(/\/+$/, ""),
    publicOrigin: publicOriginOf(environment.CONSOLE_PUBLIC_ORIGIN?.trim() || DEFAULT_PUBLIC_ORIGIN),
  };
}

const LOOPBACK_HOSTS = ["localhost", "127.0.0.1", "[::1]"];

// OAuth sends codes and tokens to it, so https, or http on this host alone; an origin, so no path, query or user.
export function publicOriginOf(value: string): string {
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    throw new Error("CONSOLE_PUBLIC_ORIGIN must be an origin, such as https://console.example.com.");
  }
  if (url.pathname !== "/" || url.search || url.hash || url.username || url.password) {
    throw new Error(
      "CONSOLE_PUBLIC_ORIGIN must be an origin alone, such as https://console.example.com: no path or query.",
    );
  }
  if (url.protocol !== "https:" && !(url.protocol === "http:" && LOOPBACK_HOSTS.includes(url.hostname))) {
    throw new Error("CONSOLE_PUBLIC_ORIGIN must be https, or http on localhost, 127.0.0.1 or [::1].");
  }
  return url.origin;
}

function httpUrl(name: string, value: string): string {
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    throw new Error(`${name} must be an http or https URL.`);
  }
  if ((url.protocol !== "http:" && url.protocol !== "https:") || url.username || url.password) {
    throw new Error(`${name} must be an http or https URL without credentials.`);
  }
  return value;
}

// Only a development console may run without them: elsewhere every page would answer 503.
function backendOf(environment: AdminRuntimeEnvironment): BackendConfig {
  const development = environment.NODE_ENV === "development";
  const url = environment.FIATLESS_BASE_URL?.trim() || (development ? DEVELOPMENT_BACKEND_URL : "");
  if (url === "") throw new Error("FIATLESS_BASE_URL is required: the URL of the Fiatless api.");
  const key = environment.FIATLESS_API_KEY ?? "";
  if (key.trim() === "" && !development) {
    throw new Error("FIATLESS_API_KEY is required: the console's key for the Fiatless api.");
  }
  return { url: httpUrl("FIATLESS_BASE_URL", url).replace(/\/+$/, ""), key };
}

// Every console session runs without JIT: on stale statistics it compiled a view's every branch for a 1 ms read.
export function withoutJit(databaseUrl: string): string {
  const url = new URL(databaseUrl);
  url.searchParams.set("options", [url.searchParams.get("options"), "-c jit=off"].filter(Boolean).join(" "));
  return url.toString();
}

// node-postgres reads only a lowercase sslrootcert, the last one given, and quotes no setting when it cannot.
function assertDatabaseCA(rootCerts: [string, string][]): void {
  if (rootCerts.length !== 1 || rootCerts[0][0] !== "sslrootcert") {
    throw new Error("DATABASE_URL must name its database CA bundle once, as a lowercase sslrootcert=<path>.");
  }
  let bundle: string;
  try {
    bundle = readFileSync(rootCerts[0][1], "utf8");
  } catch (error: unknown) {
    throw new Error(
      `DATABASE_URL's sslrootcert names a file the console cannot read (${(error as NodeJS.ErrnoException).code ?? "unreadable"}): ` +
        "mount your database's CA bundle into the admin container and name its path there.",
    );
  }
  if (!bundle.includes("-----BEGIN CERTIFICATE-----")) {
    throw new Error(
      "DATABASE_URL's sslrootcert names a file that holds no PEM certificate: give it your database provider's CA bundle.",
    );
  }
}
