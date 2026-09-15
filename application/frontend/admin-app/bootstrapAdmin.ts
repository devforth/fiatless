const BOOTSTRAP_EMAIL_ENV = "ADMINFORTH_BOOTSTRAP_EMAIL";
const BOOTSTRAP_PASSWORD_ENV = "ADMINFORTH_BOOTSTRAP_PASSWORD";

const MIN_PASSWORD_LENGTH = {
  mainnet: 16,
  testnet: 12,
} as const;

const KNOWN_WEAK_PASSWORDS = new Set([
  "12345678",
  "123456789",
  "1234567890",
  "admin",
  "administrator",
  "adminforth",
  "changeme",
  "letmein",
  "password",
  "password1",
  "password123",
  "qwerty",
  "qwerty123",
  "root",
  "toor",
  "welcome",
  "welcome123",
]);

const WEAK_PASSWORD_PREFIXES = [
  "adminforth",
  "changeme",
  "fiatless",
  "letmein",
  "password",
  "qwerty",
  "welcome",
];

export type AdminBootstrapMode = keyof typeof MIN_PASSWORD_LENGTH;

export interface AdminBootstrapEnvironment {
  readonly ADMINFORTH_BOOTSTRAP_EMAIL?: string;
  readonly ADMINFORTH_BOOTSTRAP_PASSWORD?: string;
}

export interface AdminBootstrapRecord {
  email: string;
  password_hash: string;
  /**
   * The name of an admin_roles row. Not a closed union any more: roles are data
   * as of migration 19, and the foreign key is what refuses a name that has no
   * row. The one name this file uses is seeded by that migration.
   */
  role: string;
}

export interface AdminBootstrapUsers {
  count(): Promise<number>;
  create(record: AdminBootstrapRecord): Promise<{
    ok: boolean;
    error?: string;
  }>;
}

export interface BootstrapAdminOptions {
  users: AdminBootstrapUsers;
  environment: AdminBootstrapEnvironment;
  mode: AdminBootstrapMode;
  hashPassword(password: string): Promise<string>;
  /**
   * Supplied only by the process entrypoint: on testnet with no configured
   * credential, the first boot mints one and returns it for a single reveal.
   */
  generatePassword?(): string;
}

export type BootstrapAdminResult =
  | { status: "existing"; userCount: number }
  | { status: "created"; email: string; generatedPassword?: string };

/**
 * The default identity for an unconfigured testnet stack; its local part is
 * not a substring any generated password can contain.
 */
export const DEFAULT_TESTNET_BOOTSTRAP_EMAIL = "admin@fiatless.local";

/**
 * Generates a bootstrap credential the strength rules provably accept. The
 * alphabet is 0-9a-f, so the output cannot contain "admin", "password" or any
 * other weak marker and cannot collide with an email local part; a base64
 * credential would fail a boot roughly once in millions.
 */
export function generateBootstrapPassword(randomBytes: (size: number) => Uint8Array): string {
  const bytes = randomBytes(24);
  if (bytes.length !== 24) {
    throw new Error("bootstrap password generation received a short random buffer.");
  }
  return [...bytes].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

function requireBootstrapCredentials(
  environment: AdminBootstrapEnvironment,
  mode: AdminBootstrapMode,
  generatePassword: (() => string) | undefined,
): { email: string; password: string; generated: boolean } {
  const configuredEmail = environment[BOOTSTRAP_EMAIL_ENV]?.trim();
  const configuredPassword = environment[BOOTSTRAP_PASSWORD_ENV];

  // A testnet stack with no configuration must still reach a usable admin.
  // Mainnet stays fail-closed: an auto-generated production credential would
  // have to be revealed through the logs.
  const mayGenerate =
    mode === "testnet" &&
    generatePassword !== undefined &&
    (configuredPassword === undefined || configuredPassword.length === 0);

  const email = configuredEmail || (mayGenerate ? DEFAULT_TESTNET_BOOTSTRAP_EMAIL : configuredEmail);
  const password = mayGenerate ? generatePassword!() : configuredPassword;

  if (!email || password === undefined || password.length === 0) {
    throw new Error(
      `An empty admin_users table requires explicit ${BOOTSTRAP_EMAIL_ENV} and ${BOOTSTRAP_PASSWORD_ENV}.`,
    );
  }
  if (email.length > 254 || !/^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$/.test(email)) {
    throw new Error(`${BOOTSTRAP_EMAIL_ENV} must be a valid email address.`);
  }
  if (password !== password.trim()) {
    throw new Error(`${BOOTSTRAP_PASSWORD_ENV} must not have leading or trailing whitespace.`);
  }
  return { email, password, generated: mayGenerate };
}

function assertStrongBootstrapPassword(
  email: string,
  password: string,
  mode: AdminBootstrapMode,
): void {
  const minimumLength = MIN_PASSWORD_LENGTH[mode];
  if ([...password].length < minimumLength) {
    throw new Error(
      `${BOOTSTRAP_PASSWORD_ENV} must be at least ${minimumLength} characters in ${mode} mode.`,
    );
  }

  const normalized = password.toLowerCase().replace(/[^a-z0-9]/g, "");
  const emailLocalPart = email.slice(0, email.indexOf("@")).toLowerCase().replace(/[^a-z0-9]/g, "");
  const isKnown =
    KNOWN_WEAK_PASSWORDS.has(normalized) ||
    WEAK_PASSWORD_PREFIXES.some((prefix) => normalized.startsWith(prefix));
  const repeatsShortPattern = /^(.{1,4})\1+$/.test(password);
  const containsIdentity = emailLocalPart.length >= 4 && normalized.includes(emailLocalPart);

  if (isKnown || repeatsShortPattern || containsIdentity) {
    throw new Error(
      `${BOOTSTRAP_PASSWORD_ENV} is a known or weak credential; use a unique generated secret.`,
    );
  }
}

export async function bootstrapAdminUser({
  users,
  environment,
  mode,
  hashPassword,
  generatePassword,
}: BootstrapAdminOptions): Promise<BootstrapAdminResult> {
  const userCount = await users.count();
  if (!Number.isSafeInteger(userCount) || userCount < 0) {
    throw new Error("AdminForth returned an invalid admin user count.");
  }
  if (userCount > 0) {
    return { status: "existing", userCount };
  }

  const { email, password, generated } = requireBootstrapCredentials(environment, mode, generatePassword);
  assertStrongBootstrapPassword(email, password, mode);

  const passwordHash = await hashPassword(password);
  if (typeof passwordHash !== "string" || passwordHash.trim().length === 0) {
    throw new Error("AdminForth password hashing returned an empty result.");
  }

  const creation = await users.create({
    email,
    password_hash: passwordHash,
    // The seeded security_admin holds the `*` grant (seedRoles.ts), so the
    // first account can reach every door -- including doors added after it was
    // created, which is the reason `*` exists at all. Narrowing it is a console
    // action, not a code change: give this account a smaller role once a second
    // administrator exists (lockout.ts refuses the change that would leave
    // none).
    role: "security_admin",
  });
  if (!creation?.ok) {
    throw new Error(
      `Failed to create the bootstrap AdminForth security admin${creation?.error ? `: ${creation.error}` : "."}`,
    );
  }

  return generated ? { status: "created", email, generatedPassword: password } : { status: "created", email };
}

/**
 * The one-time reveal of a credential the process minted itself; null for an
 * operator-supplied password, which must not be echoed into the logs.
 */
export function describeGeneratedCredential(result: BootstrapAdminResult): string | null {
  if (result.status !== "created" || !result.generatedPassword) {
    return null;
  }
  return [
    "",
    "═".repeat(72),
    "  FIATLESS — first boot: a security admin was created with a generated password.",
    "  This is shown ONCE. Store it now; it is not recoverable from the database.",
    "",
    `    email:    ${result.email}`,
    `    password: ${result.generatedPassword}`,
    "",
    "  Change it after signing in, or set ADMINFORTH_BOOTSTRAP_EMAIL and",
    "  ADMINFORTH_BOOTSTRAP_PASSWORD to own the credential yourself.",
    "═".repeat(72),
    "",
  ].join("\n");
}
