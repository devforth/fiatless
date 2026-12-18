// A fresh second factor for a change to what holds money back, or to who may sign in and what they may do, even inside a
// signed-in session. The two-factor plugin checks the code, counts a wrong one against the account and opens its grace
// window (twoFactorOptions); the console's own fence, the account's last used step, spends each code once, as at sign-in.

import type { AdminUser, IAdminForth, IHttpServer } from "adminforth";
import { STEP_UP_HEADER, STEP_UP_PROMPT } from "../custom/shared/stepUp.js";

export type StepUpRequest = {
  headers: Record<string, unknown>;
  cookies: { key: string; value: string }[];
  response?: { setHeader(name: string, value: string): void };
};

type Verified = { ok?: boolean; error?: string };
type Plugin = {
  verify(confirmation: unknown, opts: { adminUser: AdminUser; userPk: string; extra: unknown }): Promise<Verified>;
  verifyAuto(adminUser: AdminUser, description: string): Promise<Verified>;
  spend(pk: string, code: unknown): Promise<string | null>;
};

const pluginOf = (admin: IAdminForth) => admin.getPluginByClassName("TwoFactorsAuthPlugin") as unknown as Plugin;

/** The refusal, or null once a fresh code (or the grace window after one) confirms this person's change. */
export async function stepUpRefusal(
  admin: IAdminForth,
  adminUser: AdminUser,
  request: StepUpRequest,
): Promise<string | null> {
  const plugin = pluginOf(admin);
  const raw = request.headers[STEP_UP_HEADER.toLowerCase()];
  let confirmation: { mode?: unknown; result?: unknown } | undefined;
  if (typeof raw === "string" && raw !== "") {
    try {
      confirmation = JSON.parse(raw);
    } catch {
      return STEP_UP_PROMPT;
    }
    // A code alone: a token or a passkey this console never issues confirms nothing.
    if (confirmation?.mode !== "totp") return STEP_UP_PROMPT;
  }
  const pk = String(adminUser.pk);
  // A wrong code goes to the plugin, which refuses it and counts it; a right one is spent first, so it confirms once.
  const replayed = confirmation ? await plugin.spend(pk, confirmation.result) : null;
  if (replayed) return replayed;
  const verified = await plugin.verify(confirmation, {
    adminUser,
    userPk: pk,
    extra: { headers: request.headers, cookies: request.cookies, response: request.response },
  });
  return verified.error === undefined ? null : confirmation ? verified.error : STEP_UP_PROMPT;
}

type WriteExtra = { headers?: Record<string, unknown>; cookies?: StepUpRequest["cookies"]; response?: unknown };

/** An AdminForth write (a hook, an action, a plugin's door): the refusal, or null once it is confirmed. A code in the
 *  header or the same browser's window, as at a money door; otherwise the plugin's dialog asks in the tab that sent the
 *  write (its code is spent by src/twoFactor.ts), and a request from no console tab is refused. */
export async function stepUpWrite(
  admin: IAdminForth,
  adminUser: AdminUser,
  extra: WriteExtra | undefined,
  description: string,
): Promise<string | null> {
  const request = {
    headers: extra?.headers ?? {},
    cookies: extra?.cookies ?? [],
    response: extra?.response as StepUpRequest["response"],
  };
  const refusal = await stepUpRefusal(admin, adminUser, request);
  if (refusal !== STEP_UP_PROMPT || request.headers[STEP_UP_HEADER.toLowerCase()] !== undefined) return refusal;
  const confirmed = await pluginOf(admin).verifyAuto(adminUser, description);
  return confirmed.ok === true ? null : (confirmed.error ?? STEP_UP_PROMPT);
}

/** A save hook's answer: the write goes on, or is refused with the step-up's words. */
export async function stepUpHook(
  context: { adminforth: IAdminForth; adminUser: AdminUser; extra?: WriteExtra },
  description: string,
): Promise<{ ok: true } | { ok: false; error: string }> {
  const refusal = await stepUpWrite(context.adminforth, context.adminUser, context.extra, description);
  return refusal === null ? { ok: true } : { ok: false, error: refusal };
}

/** An express request's cookies as AdminForth reads them. */
export const cookiesOf = (header: unknown): StepUpRequest["cookies"] =>
  typeof header === "string" && header !== ""
    ? header.split("; ").map((part) => {
        const at = part.indexOf("=");
        return at < 0 ? { key: part, value: "" } : { key: part.slice(0, at), value: part.slice(at + 1) };
      })
    : [];

export const CONSENT_PATH = "/mcp/oauth/authorization";

type ConsentInput = WriteExtra & { body?: unknown; adminUser: AdminUser; response: { setStatus(code: number): void } };

// An AI client's OAuth sign-in makes its connection on the client's own call, with no tab to ask in: the person's
// approval on the consent page asks for the code instead.
export function stepUpConsent(plugin: { setupEndpoints(server: IHttpServer): void; adminforth: IAdminForth }): void {
  const setup = plugin.setupEndpoints.bind(plugin);
  plugin.setupEndpoints = (server) => {
    const door: IHttpServer = Object.create(server);
    door.endpoint = ((options: Parameters<IHttpServer["endpoint"]>[0]) => {
      if (options.method !== "POST" || options.path !== CONSENT_PATH) return server.endpoint(options);
      const handle = options.handler as (input: unknown) => Promise<unknown>;
      return server.endpoint({
        ...options,
        handler: async (input: ConsentInput) => {
          if ((input.body as { approved?: unknown } | undefined)?.approved === true) {
            const description = "Connect an AI client to your account";
            const refusal = await stepUpWrite(plugin.adminforth, input.adminUser, input, description);
            if (refusal) {
              input.response.setStatus(403);
              return { error: "access_denied", error_description: refusal };
            }
          }
          return handle(input);
        },
      } as never);
    }) as IHttpServer["endpoint"];
    setup(door);
  };
}
