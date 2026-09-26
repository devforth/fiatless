// A second sign-in factor (TOTP) for every console account: no skip, no switch that turns it off.

import Plugin from "@adminforth/two-factors-auth";
import { RateLimiter } from "adminforth";
import { verifyToken } from "node-2fa";
import type {
  AdminForthResourceInput,
  AdminUserAuthorizeFunction,
  HttpExtra,
  IAdminForth,
  IAdminForthHttpResponse,
  IHttpServer,
} from "adminforth";
import { deploymentModeLabel, resolveDeploymentMode } from "./custom/deploymentMode.js";
import { SERVER_ONLY_FIELDS, doorKey } from "./permissions.js";

/** admin_users column (migration 47). NULL: the account sets up an authenticator at its next sign-in. */
export const TWO_FACTOR_SECRET = "twofa_secret";

export const TWO_FACTOR_RESET = doorKey("twofa.reset");

export const hasFactorOnRecord = (account: unknown): boolean =>
  Boolean((account as Record<string, unknown> | null | undefined)?.[TWO_FACTOR_SECRET]);

export const CONFIRM_LOGIN_PATH = "/plugin/twofa/confirmLogin";

// Counted per account: the plugin's own limit is per client IP, which comes from spoofable headers.
export const CODE_ATTEMPTS = "10/15m";

export const REPLAYED_CODE = "This code was already used. Wait for the next one.";

// Atomic, so two requests carrying one code cannot both pass (migration 47).
export const SPEND_STEP_SQL = `UPDATE public.admin_users SET twofa_last_step = $2
   WHERE id = $1 AND (twofa_last_step IS NULL OR twofa_last_step < $2) RETURNING id`;

const stepOf = (ms: number) => Math.floor(ms / 30_000);

/** The 30-second step a code matches, checked as the plugin checks it, or null. */
export function totpStep(secret: string, code: unknown, window: number): number | null {
  for (;;) {
    const step = stepOf(Date.now());
    const match = typeof code === "string" ? verifyToken(secret, code, window) : null;
    // node-2fa reads the clock itself: across a step boundary the delta is from the next step, so read again.
    if (stepOf(Date.now()) === step) return match ? step + match.delta : null;
  }
}

export function twoFactorOptions(mode: unknown) {
  return {
    twoFaSecretFieldName: TWO_FACTOR_SECRET,
    // The second step shows no mode pill, so the authenticator entry names the deployment.
    customBrandPrefix: `Fiatless ${deploymentModeLabel(resolveDeploymentMode({ mode }))}`,
    // Time to scan the QR code on a first sign-in; the plugin's default is one minute.
    totpSetupValidityPeriod: "5m",
  } as const;
}

type Endpoint = Parameters<IHttpServer["endpoint"]>[0];

// Same class name as upstream: AdminForth keys component paths and plugin lookups by it.
class TwoFactorsAuthPlugin extends Plugin {
  modifyResourceConfig(adminforth: IAdminForth, resourceConfig: Parameters<Plugin["modifyResourceConfig"]>[1]): void {
    super.modifyResourceConfig(adminforth, resourceConfig);
    // A connector update publishes its raw values to the record's show page, so enrolling would send the secret there.
    const broker = adminforth.websocket as unknown as { publish(topic: string, data: unknown, filter?: unknown): Promise<void> };
    const publish = broker.publish.bind(broker);
    broker.publish = (topic, data, filter) => publish(topic, withoutServerOnlyUpdates(topic, data), filter);
    // No session id, or no factor on record: refused. user-sessions admits a token without a session id, which skips both.
    (adminforth.config.auth!.adminUserAuthorize as AdminUserAuthorizeFunction[]).push(async (context) => {
      if (!context?.adminUser?.sessionId) return { allowed: false, error: "No session. Sign in again." };
      return hasFactorOnRecord(context.adminUser.dbUser) ? { allowed: true } : { allowed: false, error: "No second factor on record." };
    });
  }

  setupEndpoints(server: IHttpServer): void {
    const requests = new WeakMap<object, { extra: HttpExtra; sessions: Promise<unknown>[] }>();
    const attempts = new RateLimiter(CODE_ATTEMPTS);
    const auth = this.adminforth.auth;
    // The plugin neither awaits the session hooks nor passes the request: user-sessions would record it late and IP-less.
    this.cookieService.setAuthCookie = (options) => {
      const request = requests.get(options.response);
      const session = auth.setAuthCookie({ ...options, extra: request?.extra });
      if (request) request.sessions.push(session);
      else session.catch((error: unknown) => console.error(`Second factor: the session was not recorded: ${String(error)}`));
    };

    const wrap = (endpoint: Endpoint): Endpoint => ({
      ...endpoint,
      handler: async (input: Parameters<Endpoint["handler"]>[0]) => {
        if (endpoint.path === CONFIRM_LOGIN_PATH) {
          const pending = await this.cookieService.verifyTotpTemporary(input.cookies);
          if (pending && !(await attempts.consume(String(pending.pk)))) {
            input.response.setStatus(429);
            return { error: "Too many codes for this account. Wait 15 minutes, then sign in again." };
          }
          if (pending && !(await this.spendStep(pending, (input.body as { code?: unknown } | undefined)?.code))) {
            input.response.setStatus(403);
            return { error: REPLAYED_CODE };
          }
        }
        const request = { extra: extraOf(input), sessions: [] as Promise<unknown>[] };
        requests.set(input.response, request);
        const output = await (endpoint.handler as (input: unknown) => Promise<unknown>)(input);
        await Promise.all(request.sessions);
        return output;
      },
    }) as Endpoint;

    super.setupEndpoints({ endpoint: (endpoint: Endpoint) => server.endpoint(wrap(endpoint) as never) } as IHttpServer);
  }

  // Spent before the plugin issues a session; a wrong code is left for the plugin to refuse.
  private async spendStep(pending: { pk: string; newSecret?: string }, code: unknown): Promise<boolean> {
    const user = pending.newSecret ? null : await this.userRepository.getAuthUser(pending.pk);
    const secret = pending.newSecret ?? (user ? this.userRepository.getSecret(user) : null);
    const step = secret ? totpStep(secret, code, this.options.timeStepWindow ?? 1) : null;
    if (step === null) return true;
    const { rows } = await this.adminforth.resource("admin_users").dataConnector.client.query(SPEND_STEP_SQL, [pending.pk, step]);
    return rows.length > 0;
  }
}

function extraOf(input: {
  body?: unknown;
  query?: unknown;
  headers?: unknown;
  cookies?: unknown;
  requestUrl?: string;
  response: IAdminForthHttpResponse;
}): HttpExtra {
  return {
    body: input.body,
    query: (input.query ?? {}) as HttpExtra["query"],
    headers: (input.headers ?? {}) as HttpExtra["headers"],
    cookies: (input.cookies ?? []) as HttpExtra["cookies"],
    requestUrl: input.requestUrl ?? "",
    response: input.response,
  };
}

// Show-page updates carry the connector's raw values; a server-only column never leaves the server.
export function withoutServerOnlyUpdates(topic: string, data: unknown): unknown {
  const message = data as { resourceId?: unknown; updates?: unknown } | null;
  if (!topic.startsWith("/showPage/") || !message || typeof message.updates !== "object" || message.updates === null) {
    return data;
  }
  const withheld = SERVER_ONLY_FIELDS.filter((field) => field.resourceId === message.resourceId).map((field) => field.column);
  if (withheld.length === 0) return data;
  const updates = Object.fromEntries(
    Object.entries(message.updates as Record<string, unknown>).filter(([column]) => !withheld.includes(column)),
  );
  return { ...message, updates };
}

export function withTwoFactor<T extends AdminForthResourceInput>(resource: T, mode: unknown): T {
  return { ...resource, plugins: [...(resource.plugins ?? []), new TwoFactorsAuthPlugin(twoFactorOptions(mode))] };
}
