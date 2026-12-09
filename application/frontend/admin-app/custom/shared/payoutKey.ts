// Whether this console's own API key may create payouts: the backend names its scopes (GET /key), and refuses a create
// with permission_denied when it holds no payouts:write. Without it, Payouts and New payout say so instead of a form.
import { DEFAULT_DOCS_URL } from "./runbooks.js";

/** The docs section that says how to give the console's key payouts:write, and what that costs. */
export const consoleKeyLink = (docs: string = DEFAULT_DOCS_URL) => `${docs}/operate/run/access#console-key`;

/** The access read (GET /withdrawals/access): false only when the backend said the key cannot; unknown counts as can. */
export const keyCreatesPayouts = (ok: boolean, body: unknown) =>
  !(ok && (body as { creates_payouts?: unknown } | null)?.creates_payouts === false);

/** The backend's 403 for the console's key, as src/api/publicApi.ts refusalOf passes it on: not the session's role. */
export const keyRefused = (status: number, body: unknown) =>
  status === 403 && (body as { error?: { code?: unknown } } | null)?.error?.code === "permission_denied";
