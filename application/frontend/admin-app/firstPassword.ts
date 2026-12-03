// SC-6: the first account's password is printed to the container log, or sits in the environment. A sign-in with it
// only chooses the account's own password; the authenticator is set up at the sign-in with the new one.

import { randomUUID } from "node:crypto";
import AdminForth from "adminforth";
import type { BeforeLoginConfirmationFunction, IAdminForth, IHttpServer } from "adminforth";
import { auditSource } from "./consoleAudit.js";

/** admin_users column (migration 199): true while the account holds the password it was created with at first start. */
export const PASSWORD_CHANGE_REQUIRED = "password_change_required";

/** The sign-in step's page, without the console chrome, and its route under /adminapi/v1. */
export const SET_PASSWORD_PAGE = "/set-password";
export const FIRST_PASSWORD_PATH = "/first-password";

// The cookie that carries a password-checked sign-in to that page, and the JWT type inside it.
export const FIRST_PASSWORD_COOKIE = "first_password";
const FIRST_PASSWORD_FOR_SECONDS = 15 * 60;

// The Users page's rule for a changed password (resources/adminuser.ts declares the same two).
export const PASSWORD_MIN_LENGTH = 12;
export const PASSWORD_PATTERN = {
  ...AdminForth.Utils.PASSWORD_VALIDATORS.UP_LOW_NUM,
  message: "Use an uppercase letter, a lowercase letter and a digit.",
};

export const SIGN_IN_ENDED = "This sign-in has ended. Sign in again.";
export const SAME_PASSWORD = "Choose a password other than the first one.";

// Only while the flag stands, under the password the sign-in checked, with its audit row: two tabs cannot both set one.
export const FIRST_PASSWORD_SQL = `WITH changed AS (
  UPDATE public.admin_users SET password_hash = $2, password_change_required = false
   WHERE id = $1 AND password_change_required AND password_hash = $3
  RETURNING id, email, role)
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, request_id, source_ip, user_agent)
SELECT $4::uuid, 'admin_user', changed.email, 'admin_console.admin_users.first_password_set', 'admin_user', changed.id::text,
       jsonb_build_object('actor_role', changed.role), $5::text, $6::inet, $7::text
  FROM changed RETURNING target_id`;

/** Why a new password is refused, or null. */
export function newPasswordRefusal(password: unknown): string | null {
  if (typeof password !== "string" || [...password].length < PASSWORD_MIN_LENGTH) {
    return `Use at least ${PASSWORD_MIN_LENGTH} characters.`;
  }
  return new RegExp(PASSWORD_PATTERN.regExp).test(password) ? null : PASSWORD_PATTERN.message;
}

const requiresChange = (account: unknown): boolean =>
  Boolean((account as Record<string, unknown> | null | undefined)?.[PASSWORD_CHANGE_REQUIRED]);

/** A keyed fingerprint of the account's password hash (twoFactor.ts credentialOf): the cookie's payload is readable. */
export type Credential = (account: unknown) => string | null;

/** Ahead of the second factor's hooks: a first password opens no session and starts no second step. */
export function firstPasswordStep(credentialOf: Credential): BeforeLoginConfirmationFunction {
  return async (input) => {
    if (!input || !requiresChange(input.adminUser.dbUser)) return { body: {} };
    // No response to carry the cookie: refused, never passed on to the second factor's step.
    if (!input.extra?.response) return { error: SIGN_IN_ENDED, body: { allowedLogin: false } };
    const value = input.adminforth.auth.issueJWT(
      { pk: String(input.adminUser.pk), credential: credentialOf(input.adminUser.dbUser) },
      FIRST_PASSWORD_COOKIE, `${FIRST_PASSWORD_FOR_SECONDS}s`,
    );
    input.adminforth.auth.setCustomCookie({
      response: input.extra.response,
      payload: { name: FIRST_PASSWORD_COOKIE, value, httpOnly: true, expirySeconds: FIRST_PASSWORD_FOR_SECONDS },
    });
    return { body: { redirectTo: SET_PASSWORD_PAGE, allowedLogin: false } };
  };
}

type Endpoint = Parameters<IHttpServer["endpoint"]>[0];

/** POST {password}: the account's own password in place of the first one; the next sign-in sets up the authenticator. */
export function firstPasswordEndpoint(adminforth: IAdminForth, credentialOf: Credential): Endpoint {
  return {
    noAuth: true,
    method: "POST",
    path: FIRST_PASSWORD_PATH,
    handler: async ({ body, cookies, response }) => {
      const token = adminforth.auth.getCustomCookie({ cookies, name: FIRST_PASSWORD_COOKIE });
      const pending = (token ? await adminforth.auth.verify(token, FIRST_PASSWORD_COOKIE, true) : null) as
        { credential?: unknown; dbUser?: Record<string, unknown> } | null;
      const account = pending?.dbUser;
      const hash = account?.password_hash;
      // A password set since that sign-in, by anyone, ends it.
      if (!account || !requiresChange(account) || typeof hash !== "string" || hash === "" ||
        credentialOf(account) !== pending?.credential) {
        response.setStatus(403);
        return { error: SIGN_IN_ENDED };
      }
      const password = (body as { password?: unknown } | undefined)?.password;
      const refusal = newPasswordRefusal(password) ??
        (await AdminForth.Utils.verifyPassword(password as string, hash) ? SAME_PASSWORD : null);
      if (refusal) {
        response.setStatus(400);
        return { error: refusal };
      }
      const source = auditSource();
      const client = adminforth.resource("admin_users").dataConnector.client as {
        query(sql: string, params: unknown[]): Promise<{ rows: unknown[] }>;
      };
      const { rows } = await client.query(FIRST_PASSWORD_SQL, [
        String(account.id), await AdminForth.Utils.generatePasswordHash(password as string), hash, randomUUID(),
        source?.request_id ?? null, source?.source_ip ?? null, source?.user_agent ?? null,
      ]);
      adminforth.auth.removeCustomCookie({ response, name: FIRST_PASSWORD_COOKIE });
      if (rows.length === 0) {
        response.setStatus(409);
        return { error: SIGN_IN_ENDED };
      }
      return { ok: true };
    },
  };
}
