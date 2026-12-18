// A second sign-in factor (TOTP) for every console account: no skip, no switch that turns it off.

import { createHmac, randomUUID, timingSafeEqual } from "node:crypto";
import Plugin from "@adminforth/two-factors-auth";
import { RateLimiter, type RateLimitString } from "adminforth";
import type {
  AdminForthResource,
  AdminForthResourceInput,
  AdminUserAuthorizeFunction,
  BeforeLoginConfirmationFunction,
  IAdminForth,
  IHttpServer,
} from "adminforth";
import { auditSource, guardWithAudit, type ConsoleAuditSink } from "./consoleAudit.js";
import { deploymentModeLabel, resolveDeploymentMode } from "../custom/shared/deploymentMode.js";
import { SET_PASSWORD_PAGE, firstPasswordEndpoint, firstPasswordStep } from "./firstPassword.js";
import { doorKey } from "./permissions.js";
import { isMcpRequest } from "./mcp.js";

/** admin_users column. NULL: the account sets up an authenticator at its next sign-in. */
export const TWO_FACTOR_SECRET = "twofa_secret";

export const TWO_FACTOR_RESET = doorKey("twofa.reset");

export const hasFactorOnRecord = (account: unknown): boolean =>
  Boolean((account as Record<string, unknown> | null | undefined)?.[TWO_FACTOR_SECRET]);

type AuthorizeContext = { adminUser?: { sessionId?: unknown; dbUser?: unknown }; extra?: { requestUrl?: unknown } };

// No session id, or no factor on record: refused. user-sessions admits a token without a session id, which skips both.
// An AI client's MCP request has its connection instead, which @adminforth/mcp found in its table (src/mcp.ts).
export async function sessionWithFactor(context?: AuthorizeContext): Promise<{ allowed: boolean; error?: string }> {
  if (!context?.adminUser?.sessionId && !isMcpRequest(context?.extra?.requestUrl)) {
    return { allowed: false, error: "No session. Sign in again." };
  }
  return hasFactorOnRecord(context?.adminUser?.dbUser)
    ? { allowed: true }
    : { allowed: false, error: "No second factor on record." };
}

export const CONFIRM_LOGIN_PATH = "/plugin/twofa/confirmLogin";

// Counted per account: the plugin's own limit is per client IP, which comes from spoofable headers.
export const CODE_ATTEMPTS = "10/15m";

// The audit row's actor when that limit locks an account: the console itself, as seedRoles.ts names its startup.
export const CODE_LIMIT_ACTOR = "console-code-limit";

export const REPLAYED_CODE = "This code was already used. Wait for the next one.";

// The plugin's own words for a code it refuses.
export const WRONG_CODE = "Wrong or expired OTP code";

// The plugin's routes the sign-in uses; with the step-up's below, any other is dropped (passkeys are off).
export const SIGN_IN_PATHS: readonly string[] = [
  CONFIRM_LOGIN_PATH,
  "/plugin/twofa/initSetup",
  "/plugin/twofa/skip-allow",
];

// The two reads the plugin's code dialog makes on opening, for a signed-in session: neither checks a code (the money
// door does, src/stepUp.ts). Dropped, each answered the SPA's page and the dialog opened over an error.
export const STEP_UP_DIALOG_PATHS: readonly string[] = [
  "/plugin/twofa/skip-allow-modal",
  "/plugin/passkeys/getPasskeys",
];

export const STEP_UP_CODE_PATH = "/plugin/twofa/verify";

// The dialog the plugin opens for an AdminForth write (src/stepUp.ts stepUpWrite): its code check, which spends the code
// first as at sign-in, and its answer, which takes only that check's token or the window's approval.
export const STEP_UP_WRITE_PATHS: readonly string[] = [STEP_UP_CODE_PATH, "/plugin/passkeys/resolveVerifyAuto"];

// Atomic, so two requests carrying one code cannot both pass.
export const SPEND_STEP_SQL = `UPDATE public.admin_users SET twofa_last_step = $2
   WHERE id = $1 AND (twofa_last_step IS NULL OR twofa_last_step < $2) RETURNING id`;

// Only into an empty slot, under the password the sign-in started with, spending the code, with its audit row.
export const ENROL_SQL = `WITH enrolled AS (
  UPDATE public.admin_users SET twofa_secret = $2, twofa_last_step = $3
   WHERE id = $1 AND twofa_secret IS NULL AND password_hash = $4 AND (twofa_last_step IS NULL OR twofa_last_step < $3)
  RETURNING id, email, role)
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, request_id, source_ip, user_agent)
SELECT $5::uuid, 'admin_user', enrolled.email, 'admin_console.admin_users.twofa_enrolled', 'admin_user', enrolled.id::text,
       jsonb_build_object('actor_role', enrolled.role, 'actor_account_id', enrolled.id), $6::text, $7::inet, $8::text
  FROM enrolled RETURNING target_id`;

export const SIGN_IN_AGAIN = "This sign-in has ended. Sign in again.";
export const FACTOR_ON_RECORD = "This account already has an authenticator, or its password changed. Sign in again.";

// A keyed fingerprint, since the pending token is readable: a new password ends a sign-in still at its second step.
export function credentialOf(account: unknown): string | null {
  const hash = (account as Record<string, unknown> | null | undefined)?.password_hash;
  const secret = process.env.ADMINFORTH_SECRET;
  // Start refuses a missing secret (runtimeAdmission.ts); never a key of "", which anyone could compute.
  if (!secret) throw new Error("ADMINFORTH_SECRET is not set");
  return typeof hash === "string" && hash !== "" ? createHmac("sha256", secret).update(hash).digest("base64url") : null;
}

type Pending = { pk: string; newSecret?: string; credential?: string | null };

const stepOf = (ms: number) => Math.floor(ms / 30_000);
const BASE32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";

/** RFC 6238 (SHA-1, six digits) at a 30-second step, zero-padded as an authenticator shows it; null for a bad secret. */
export function totpCode(secret: string, step: number): string | null {
  const digits = [...secret.replace(/\W+/g, "").toUpperCase()].map((char) => BASE32.indexOf(char));
  if (digits.length === 0 || digits.includes(-1)) return null;
  const bits = digits.map((digit) => digit.toString(2).padStart(5, "0")).join("");
  const key = Buffer.from((bits.match(/.{8}/g) ?? []).map((byte) => parseInt(byte, 2)));
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(step));
  const digest = createHmac("sha1", key).update(counter).digest();
  const value = digest.readUInt32BE(digest[digest.length - 1] & 0xf) & 0x7fffffff;
  return String(value % 1_000_000).padStart(6, "0");
}

/** The step a code matches within the window, or null: the replay fence needs it, and the plugin keeps its finder private. */
export function totpStep(secret: string, code: unknown, window: number): number | null {
  if (typeof code !== "string") return null;
  const typed = Buffer.from(code.replace(/\W+/g, ""));
  const now = stepOf(Date.now());
  for (let step = now - window; step <= now + window; step += 1) {
    const expected = Buffer.from(totpCode(secret, step) ?? "");
    if (expected.length === 6 && typed.length === 6 && timingSafeEqual(typed, expected)) return step;
  }
  return null;
}

export function twoFactorOptions(mode: unknown) {
  return {
    twoFaSecretFieldName: TWO_FACTOR_SECRET,
    // The second step shows no mode pill, so the authenticator entry names the deployment.
    customBrandPrefix: `Fiatless ${deploymentModeLabel(resolveDeploymentMode({ mode }))}`,
    // Time to scan the QR code on a first sign-in; the plugin's default is one minute.
    totpSetupValidityPeriod: "5m",
    // After a code confirms a money change (src/stepUp.ts), five minutes of changes from this browser need none: a
    // burst of approvals. The plugin binds the window to the session, the client address and the browser.
    stepUpMfaGracePeriodSeconds: STEP_UP_GRACE_SECONDS,
    // A code confirming a change is guessed no faster than one signing in.
    totpRateLimit: [CODE_ATTEMPTS] as RateLimitString[],
  } as const;
}

export const STEP_UP_GRACE_SECONDS = 300;

type Endpoint = Parameters<IHttpServer["endpoint"]>[0];

// Same class name as upstream: AdminForth keys component paths and plugin lookups by it.
class TwoFactorsAuthPlugin extends Plugin {
  // The password each password step checked, by the response that carries its pending token.
  private readonly issuedUnder = new WeakMap<object, string | null>();

  activate(resourceConfig: AdminForthResource, adminforth: IAdminForth): void {
    const steps = adminforth.config.auth!.beforeLoginConfirmation as BeforeLoginConfirmationFunction[];
    // The sign-in's steps in order: a first password is replaced (firstPassword.ts) before any second step starts.
    steps.push(firstPasswordStep(credentialOf));
    // Ahead of the plugin's own hook, which issues the pending token.
    steps.push(async (input) => {
      if (input?.extra?.response) this.issuedUnder.set(input.extra.response, credentialOf(input.adminUser.dbUser));
      return { body: {} };
    });
    super.activate(resourceConfig, adminforth);
    const issue = this.cookieService.setTotpTemporary.bind(this.cookieService);
    this.cookieService.setTotpTemporary = (response, payload) =>
      issue(response, { ...payload, credential: this.issuedUnder.get(response) ?? null } as typeof payload);
  }

  modifyResourceConfig(adminforth: IAdminForth, resourceConfig: Parameters<Plugin["modifyResourceConfig"]>[1]): void {
    super.modifyResourceConfig(adminforth, resourceConfig);
    // Beside the plugin's own sign-in pages: no console chrome, and it renders before any session exists.
    adminforth.config.customization.customPages.push({
      path: SET_PASSWORD_PAGE,
      component: { file: "@@/pages/SetPassword.vue", meta: { title: "Set your password", sidebarAndHeader: "none" } },
    });
    // The confirm wrapper enrols (ENROL_SQL); the plugin's own write would replace a factor already on record.
    this.totpService.saveSecret = async () => {};
    (adminforth.config.auth!.adminUserAuthorize as AdminUserAuthorizeFunction[]).push(sessionWithFactor);
  }

  setupEndpoints(server: IHttpServer): void {
    const attempts = new RateLimiter(CODE_ATTEMPTS);
    const wrap = (endpoint: Endpoint): Endpoint =>
      endpoint.path !== CONFIRM_LOGIN_PATH
        ? endpoint
        : ({
            ...endpoint,
            handler: async (input: Parameters<Endpoint["handler"]>[0]) => {
              const pending = (await this.cookieService.verifyTotpTemporary(input.cookies)) as Pending | null;
              // Tries this account has left after this one; -1 when it is locked already.
              const left = pending
                ? await attempts.rateLimiter.consume(String(pending.pk)).then(
                    (taken) => taken.remainingPoints,
                    () => -1,
                  )
                : null;
              if (pending && left === -1) {
                input.response.setStatus(429);
                return { error: "Too many codes for this account. Wait 15 minutes, then sign in again." };
              }
              const refusal = pending
                ? await this.admit(pending, (input.body as { code?: unknown } | undefined)?.code)
                : null;
              if (pending && refusal) {
                if (left === 0) await this.auditLock(String(pending.pk));
                input.response.setStatus(403);
                return { error: refusal };
              }
              const result = await (endpoint.handler as (input: unknown) => Promise<unknown>)(input);
              // Counted before the check so parallel guesses cannot pass the limit; an accepted code is given back.
              if (pending && (result as { allowedLogin?: unknown } | null)?.allowedLogin === true) {
                await attempts.rateLimiter.reward(String(pending.pk), 1);
              } else if (pending && left === 0) {
                // The refused code that took the last try locked the account.
                await this.auditLock(String(pending.pk));
              }
              return result;
            },
          } as Endpoint);

    // A code spent here confirms once; a code or passkey sent straight to the answer would skip this fence.
    const fenced = (endpoint: Endpoint): Endpoint =>
      ({
        ...endpoint,
        handler: async (input: Parameters<Endpoint["handler"]>[0]) => {
          const handle = endpoint.handler as (input: unknown) => Promise<unknown>;
          const body = input.body as { code?: unknown; confirmationResult?: { mode?: unknown } } | undefined;
          if (endpoint.path === STEP_UP_CODE_PATH) {
            const replayed = await this.spend(String(input.adminUser?.pk), body?.code);
            if (!replayed) return handle(input);
            input.response.setStatus(403);
            return { error: replayed };
          }
          const mode = body?.confirmationResult?.mode;
          return handle(
            mode === undefined || mode === "verifiedTotp"
              ? input
              : { ...input, body: { ...body, confirmationResult: undefined } },
          );
        },
      }) as Endpoint;

    super.setupEndpoints({
      endpoint: (endpoint: Endpoint) => {
        if (SIGN_IN_PATHS.includes(endpoint.path)) server.endpoint(wrap(endpoint) as never);
        if (STEP_UP_DIALOG_PATHS.includes(endpoint.path)) server.endpoint(endpoint as never);
        if (STEP_UP_WRITE_PATHS.includes(endpoint.path)) server.endpoint(fenced(endpoint) as never);
      },
    } as IHttpServer);
    server.endpoint(firstPasswordEndpoint(this.adminforth, credentialOf));
  }

  /** Outside sign-in, before the plugin checks a code: REPLAYED_CODE once this account spent the code's step. A code that
   *  matches no step goes on to the plugin, which refuses and counts it. */
  async spend(pk: string, code: unknown): Promise<string | null> {
    const secret = this.userRepository.getSecret(await this.userRepository.getAuthUser(pk));
    const step = secret ? totpStep(secret, code, this.options.timeStepWindow ?? 1) : null;
    if (step === null) return null;
    const client = this.adminforth.resource("admin_users").dataConnector.client;
    const { rows } = await client.query(SPEND_STEP_SQL, [pk, step]);
    return rows.length > 0 ? null : REPLAYED_CODE;
  }

  // Once per lock, so guessing at an account is visible; a failed write leaves the lock in place.
  private async auditLock(account: string): Promise<void> {
    const recorded = await guardWithAudit(this.adminforth.resource("audit_events") as unknown as ConsoleAuditSink, {
      adminUser: { pk: CODE_LIMIT_ACTOR },
      action: "admin_users.twofa_locked",
      targetType: "admin_user",
      targetId: account,
      metadata: { limit: CODE_ATTEMPTS },
    });
    // guardWithAudit logged why; the lock stands either way.
    if (!recorded.ok) console.error(`two-factor lock of ${account} was not audited`);
  }

  // Before the plugin issues a session: the refusal, or null. A code this fence cannot spend is refused here, so the
  // plugin never passes a code the fence did not spend.
  private async admit(pending: Pending, code: unknown): Promise<string | null> {
    const user = await this.userRepository.getAuthUser(pending.pk);
    const credential = credentialOf(user);
    if (credential === null || pending.credential !== credential) return SIGN_IN_AGAIN;
    const secret = pending.newSecret ?? this.userRepository.getSecret(user);
    // A factor reset since the password step: no code can finish this sign-in.
    if (!secret) return SIGN_IN_AGAIN;
    const step = totpStep(secret, code, this.options.timeStepWindow ?? 1);
    if (step === null) return WRONG_CODE;
    const client = this.adminforth.resource("admin_users").dataConnector.client;
    if (pending.newSecret) {
      const source = auditSource();
      const { rows } = await client.query(ENROL_SQL, [
        pending.pk,
        pending.newSecret,
        step,
        user.password_hash,
        randomUUID(),
        source?.request_id ?? null,
        source?.source_ip ?? null,
        source?.user_agent ?? null,
      ]);
      return rows.length > 0 ? null : FACTOR_ON_RECORD;
    }
    const { rows } = await client.query(SPEND_STEP_SQL, [pending.pk, step]);
    return rows.length > 0 ? null : REPLAYED_CODE;
  }
}

export function withTwoFactor<T extends AdminForthResourceInput>(resource: T, mode: unknown): T {
  return { ...resource, plugins: [...(resource.plugins ?? []), new TwoFactorsAuthPlugin(twoFactorOptions(mode))] };
}
