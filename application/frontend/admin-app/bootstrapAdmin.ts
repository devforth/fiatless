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
  role: "superadmin";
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
}

export type BootstrapAdminResult =
  | { status: "existing"; userCount: number }
  | { status: "created"; email: string };

function requireBootstrapCredentials(
  environment: AdminBootstrapEnvironment,
): { email: string; password: string } {
  const email = environment[BOOTSTRAP_EMAIL_ENV]?.trim();
  const password = environment[BOOTSTRAP_PASSWORD_ENV];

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
  return { email, password };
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
}: BootstrapAdminOptions): Promise<BootstrapAdminResult> {
  const userCount = await users.count();
  if (!Number.isSafeInteger(userCount) || userCount < 0) {
    throw new Error("AdminForth returned an invalid admin user count.");
  }
  if (userCount > 0) {
    return { status: "existing", userCount };
  }

  const { email, password } = requireBootstrapCredentials(environment);
  assertStrongBootstrapPassword(email, password, mode);

  const passwordHash = await hashPassword(password);
  if (typeof passwordHash !== "string" || passwordHash.trim().length === 0) {
    throw new Error("AdminForth password hashing returned an empty result.");
  }

  const creation = await users.create({
    email,
    password_hash: passwordHash,
    role: "superadmin",
  });
  if (!creation?.ok) {
    throw new Error(
      `Failed to create the bootstrap AdminForth superadmin${creation?.error ? `: ${creation.error}` : "."}`,
    );
  }

  return { status: "created", email };
}
