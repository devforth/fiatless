import { randomUUID } from "node:crypto";
import type { ConsoleAuditEntry } from "./consoleAudit.js";
import { CONSOLE_STARTUP_ACTOR } from "./seedRoles.js";

const BOOTSTRAP_EMAIL_ENV = "ADMINFORTH_BOOTSTRAP_EMAIL";
const BOOTSTRAP_PASSWORD_ENV = "ADMINFORTH_BOOTSTRAP_PASSWORD";

const MIN_PASSWORD_LENGTH = 16;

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

const WEAK_PASSWORD_PREFIXES = ["adminforth", "changeme", "fiatless", "letmein", "password", "qwerty", "welcome"];

export interface AdminBootstrapEnvironment {
  readonly ADMINFORTH_BOOTSTRAP_EMAIL?: string;
  readonly ADMINFORTH_BOOTSTRAP_PASSWORD?: string;
}

export interface AdminBootstrapRecord {
  id: string;
  email: string;
  password_hash: string;
  role: string;
  // Its first sign-in only sets the account's own password (firstPassword.ts).
  password_change_required: true;
  // A printed password signs in for FIRST_PASSWORD_HOURS; one from the environment was never printed.
  first_password_expires_at: string | null;
}

export interface AdminBootstrapUsers {
  count(): Promise<number>;
  create(record: AdminBootstrapRecord): Promise<{
    ok: boolean;
    error?: string;
  }>;
  /** Removes the only account if its printed password expired unused (DROP_EXPIRED_FIRST_SQL); true when it did. */
  dropExpiredFirst?(): Promise<boolean>;
  /** The account's audit row, written before it is created: a failed record stops it. */
  audit(entry: ConsoleAuditEntry): Promise<{ ok: boolean; error?: string }>;
}

export const FIRST_PASSWORD_HOURS = 24;

// The only account, while its printed password expired unused, and its audit row as the start (CONSOLE_STARTUP_ACTOR):
// one statement, so an account made meanwhile keeps it and the drop is never unrecorded.
export const DROP_EXPIRED_FIRST_SQL = `WITH dropped AS (
  DELETE FROM public.admin_users AS account
   WHERE account.password_change_required AND account.first_password_expires_at <= now()
     AND (SELECT count(*) FROM public.admin_users) = 1
  RETURNING account.id, account.email, account.role)
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, before_state, metadata)
SELECT gen_random_uuid(), 'admin_user', 'console-startup', 'admin_console.admin_users.delete', 'admin_user',
       dropped.id::text, jsonb_build_object('email', dropped.email, 'role', dropped.role),
       jsonb_build_object('actor_role', NULL, 'first_password_expired', true)
  FROM dropped RETURNING target_id`;

export interface BootstrapAdminOptions {
  users: AdminBootstrapUsers;
  environment: AdminBootstrapEnvironment;
  hashPassword(password: string): Promise<string>;
  /** Entrypoint only: with no password set, the first boot mints one. */
  generatePassword?(): string;
  /** Where a minted password is shown, once: the container log. Minting needs it. */
  revealPassword?(text: string): void;
}

export type BootstrapAdminResult =
  { status: "existing"; userCount: number } | { status: "created"; email: string; generated: boolean };

// Its local part is not a substring any generated password can contain.
export const DEFAULT_BOOTSTRAP_EMAIL = "admin@fiatless.local";

// Hex on purpose: it can never contain a weak marker like "admin", which base64 occasionally would.
export function generateBootstrapPassword(randomBytes: (size: number) => Uint8Array): string {
  const bytes = randomBytes(24);
  if (bytes.length !== 24) {
    throw new Error("bootstrap password generation received a short random buffer.");
  }
  return [...bytes].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

function requireBootstrapCredentials(
  environment: AdminBootstrapEnvironment,
  generatePassword: (() => string) | undefined,
  canReveal: boolean,
): { email: string; password: string; generated: boolean } {
  // As the e-mail column stores it (resources/adminuser.ts), so the log and the audit row name the stored account.
  const configuredEmail = environment[BOOTSTRAP_EMAIL_ENV]?.trim().toLowerCase();
  const configuredPassword = environment[BOOTSTRAP_PASSWORD_ENV];

  const mayGenerate =
    generatePassword !== undefined &&
    canReveal &&
    (configuredPassword === undefined || configuredPassword.length === 0);

  const email = configuredEmail || (mayGenerate ? DEFAULT_BOOTSTRAP_EMAIL : configuredEmail);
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

function assertStrongBootstrapPassword(email: string, password: string): void {
  if ([...password].length < MIN_PASSWORD_LENGTH) {
    throw new Error(`${BOOTSTRAP_PASSWORD_ENV} must be at least ${MIN_PASSWORD_LENGTH} characters.`);
  }

  const normalized = password.toLowerCase().replace(/[^a-z0-9]/g, "");
  const emailLocalPart = email
    .slice(0, email.indexOf("@"))
    .toLowerCase()
    .replace(/[^a-z0-9]/g, "");
  const isKnown =
    KNOWN_WEAK_PASSWORDS.has(normalized) || WEAK_PASSWORD_PREFIXES.some((prefix) => normalized.startsWith(prefix));
  const repeatsShortPattern = /^(.{1,4})\1+$/.test(password);
  const containsIdentity = emailLocalPart.length >= 4 && normalized.includes(emailLocalPart);

  if (isKnown || repeatsShortPattern || containsIdentity) {
    throw new Error(`${BOOTSTRAP_PASSWORD_ENV} is a known or weak credential; use a unique generated secret.`);
  }
}

// The one time the minted password is written anywhere; the database keeps only its hash.
export function describeGeneratedCredential(email: string, password: string): string {
  return [
    "",
    "═".repeat(72),
    "  FIATLESS — first start: the first console account, a security admin.",
    `  email:    ${email}`,
    `  password: ${password}`,
    "  Shown this once and never again: the database keeps only its hash. It signs in once, to set your",
    "  own password; the next sign-in sets up an authenticator app. Unused, it stops working in",
    `  ${FIRST_PASSWORD_HOURS} hours, and a start after that prints a new one. ADMINFORTH_BOOTSTRAP_EMAIL and`,
    "  ADMINFORTH_BOOTSTRAP_PASSWORD choose it instead.",
    "═".repeat(72),
    "",
  ].join("\n");
}

export async function bootstrapAdminUser({
  users,
  environment,
  hashPassword,
  generatePassword,
  revealPassword,
}: BootstrapAdminOptions): Promise<BootstrapAdminResult> {
  const userCount = await users.count();
  if (!Number.isSafeInteger(userCount) || userCount < 0) {
    throw new Error("AdminForth returned an invalid admin user count.");
  }
  // A printed password nobody used is dead after its day: the start makes its account again, as on an empty table.
  if (userCount > 1 || (userCount === 1 && !(await users.dropExpiredFirst?.()))) {
    return { status: "existing", userCount };
  }

  const { email, password, generated } = requireBootstrapCredentials(
    environment,
    generatePassword,
    revealPassword !== undefined,
  );
  assertStrongBootstrapPassword(email, password);

  const passwordHash = await hashPassword(password);
  if (typeof passwordHash !== "string" || passwordHash.trim().length === 0) {
    throw new Error("AdminForth password hashing returned an empty result.");
  }

  const record: AdminBootstrapRecord = {
    id: randomUUID(),
    email,
    password_hash: passwordHash,
    // security_admin holds *, so the first account reaches every door, including ones added later.
    role: "security_admin",
    password_change_required: true,
    first_password_expires_at: generated ? new Date(Date.now() + FIRST_PASSWORD_HOURS * 3_600_000).toISOString() : null,
  };
  // Evidence first, as for an account made under Users: a start that cannot record it makes none.
  const audited = await users.audit({
    adminUser: { pk: CONSOLE_STARTUP_ACTOR },
    action: "admin_users.bootstrap_created",
    targetType: "admin_user",
    targetId: record.id,
    after: { email, role: record.role },
    // This start removed an expired first account, whose own row its drop wrote.
    metadata: { replaced_expired_first_account: userCount === 1 },
  });

  // Shown before the account exists: an account whose only password was never shown has no door back.
  if (audited.ok && generated) revealPassword!(describeGeneratedCredential(email, password));

  const creation = audited.ok ? await users.create(record) : audited;
  if (!creation?.ok) {
    throw new Error(
      `Failed to create the bootstrap AdminForth security admin${creation?.error ? `: ${creation.error}` : "."}`,
    );
  }

  return { status: "created", email, generated };
}
