// Password guesses at the console: a strict limit per account and client address (or signed-in browser), and a
// growing wait per account that a browser which completed a sign-in skips.

import { randomUUID } from "node:crypto";
import AdminForth from "adminforth";
import type {
  AfterLoginFailedFunction,
  AfterSessionCreatedFunction,
  BeforeLoginAttemptFunction,
  BeforeLoginConfirmationFunction,
  HttpExtra,
  IAdminForth,
} from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "./consoleAudit.js";
import { logSafe, reasonOf } from "./logSafe.js";
import { accountNamed } from "./sessionStore.js";

// The audit row's actor when a limit holds sign-ins back, as twoFactor.ts's code limit names itself.
export const LOGIN_LIMIT_ACTOR = "console-login-limit";

const MINUTE = 60_000;

interface Rule {
  readonly free: number;
  readonly firstWait: number;
  readonly maxWait: number;
  readonly forget: number;
}

// Five failures from one address at one account, then 15 minutes; a correct password clears it.
export const ADDRESS_LIMIT: Rule = { free: 5, firstWait: 15 * MINUTE, maxWait: 15 * MINUTE, forget: 15 * MINUTE };
// Ten failures from anywhere, then each try from a browser that never signed in waits 1 s, doubling to 15 minutes;
// forgotten after a quiet day.
export const ACCOUNT_LIMIT: Rule = { free: 10, firstWait: 1_000, maxWait: 15 * MINUTE, forget: 24 * 60 * MINUTE };
// A full sign-in (password and code) leaves this signed cookie; it outlasts a restart, as no count of it is kept.
export const DEVICE_COOKIE = "login_device";
export const DEVICE_FOR = 30 * 24 * 60 * MINUTE;

// shortcut: in memory, so a restart forgets counts; use the database if that matters.
export const MAX_KEYS = 100_000;

class Failures {
  private readonly counts = new Map<string, { failures: number; last: number }>();

  constructor(private readonly rule: Rule) {}

  failures(key: string, now: number): number {
    const count = this.counts.get(key);
    return count && now - count.last < this.rule.forget ? count.failures : 0;
  }

  /** How long `key` waits before its next try. */
  wait(key: string, now: number): number {
    const failures = this.failures(key, now);
    if (failures < this.rule.free) return 0;
    const delay = Math.min(this.rule.firstWait * 2 ** (failures - this.rule.free), this.rule.maxWait);
    return Math.max(0, this.counts.get(key)!.last + delay - now);
  }

  add(key: string, now: number): void {
    const failures = this.failures(key, now) + 1;
    this.counts.delete(key);
    this.counts.set(key, { failures, last: now });
    // Past MAX_KEYS the oldest count below its limit goes, never one that holds nor this one: a flood frees no one.
    for (const oldest of this.counts.keys()) {
      if (this.counts.size <= MAX_KEYS || oldest === key) break;
      if (this.failures(oldest, now) < this.rule.free) this.counts.delete(oldest);
    }
  }

  takeBack(key: string): void {
    const count = this.counts.get(key);
    if (count) count.failures = Math.max(0, count.failures - 1);
  }

  clear(key: string): void {
    this.counts.delete(key);
  }
}

export interface Held {
  readonly address: string | null;
  readonly addressFailures: number;
  readonly accountFailures: number;
  readonly waitMs: number;
}

const pairOf = (account: string, address: string | null) => `${account}\n${address ?? ""}`;

export class LoginLimit {
  private readonly byAddress = new Failures(ADDRESS_LIMIT);
  private readonly byAccount = new Failures(ACCOUNT_LIMIT);
  private readonly counted = new WeakMap<
    object,
    { account: string; address: string | null; pair: string; device: boolean }
  >();

  constructor(private readonly now: () => number = () => Date.now()) {}

  /**
   * The wait before `account` may be tried from `address`, or from `device`, a browser that completed a sign-in to it;
   * 0 once this try is counted as failed until its password proves right. Counted before the check, so parallel
   * guesses cannot pass the limit.
   */
  attempt(account: string, address: string | null, request: object, device: string | null = null): number {
    const now = this.now();
    // A signed-in browser counts on its own and skips the account's wait, so guesses from elsewhere never hold it.
    const pair = pairOf(account, device === null ? address : `device ${device}`);
    const wait = Math.max(this.byAddress.wait(pair, now), device === null ? this.byAccount.wait(account, now) : 0);
    if (wait > 0) return wait;
    this.byAddress.add(pair, now);
    this.byAccount.add(account, now);
    this.counted.set(request, { account, address, pair, device: device !== null });
    return 0;
  }

  /** The password was right: its address or browser is cleared, and the account gets its try back. */
  succeeded(request: object): void {
    const counted = this.counted.get(request);
    if (!counted) return;
    this.counted.delete(request);
    this.byAddress.clear(counted.pair);
    this.byAccount.takeBack(counted.account);
  }

  /** The try failed: what it left when a limit now holds the account or its address back, else null. */
  failed(request: object): Held | null {
    const counted = this.counted.get(request);
    if (!counted) return null;
    this.counted.delete(request);
    const now = this.now();
    const waitMs = Math.max(
      this.byAddress.wait(counted.pair, now),
      counted.device ? 0 : this.byAccount.wait(counted.account, now),
    );
    if (waitMs === 0) return null;
    return {
      address: counted.address,
      addressFailures: this.byAddress.failures(counted.pair, now),
      accountFailures: this.byAccount.failures(counted.account, now),
      waitMs,
    };
  }
}

export function tooManyFailures(waitMs: number): string {
  const wait = waitMs < MINUTE ? `${Math.ceil(waitMs / 1000)} s` : `${Math.ceil(waitMs / MINUTE)} min`;
  return `Too many failed sign-ins. Try again in ${wait}.`;
}

// AdminForth passes any zone text after an IPv6 address's "%": past 64 characters it is no client's, and not kept.
const addressOf = (adminforth: IAdminForth, extra: HttpExtra): string | null => {
  const address = adminforth.auth.getClientIp(extra?.headers ?? {});
  return address && address.length <= 64 ? address : null;
};

// The id of the browser's sign-in cookie, only when ADMINFORTH_SECRET signed it for this account.
async function deviceOf(adminforth: IAdminForth, extra: HttpExtra, account: string): Promise<string | null> {
  const token = adminforth.auth.getCustomCookie({ cookies: extra?.cookies ?? [], name: DEVICE_COOKIE });
  const device = token ? await adminforth.auth.verify(token, DEVICE_COOKIE, false) : null;
  return device?.account === account && typeof device.id === "string" ? device.id : null;
}

// AdminForth's /login is the console's only password check; the plugin's code step has its own limit (twoFactor.ts).
export function loginLimitHooks(limit: LoginLimit) {
  // No password matches it; checked for a name no account has, so that answer takes as long as a wrong password's.
  const decoy = AdminForth.Utils.generatePasswordHash(randomUUID());

  // AdminForth refuses a name or password that is not text before this runs (its /login request schema).
  const beforeLoginAttempt: BeforeLoginAttemptFunction = async ({ username, adminforth, extra, tr }) => {
    const account = String(username);
    // No account's name holds a control character or passes its column's 255: refused before the count and the lookup.
    if (/\p{Cc}/u.test(account) || [...account].length > 255) {
      return { ok: false, error: await tr("Invalid username or password", "errors") };
    }
    const wait = limit.attempt(
      account,
      addressOf(adminforth, extra),
      extra,
      await deviceOf(adminforth, extra, account),
    );
    return wait === 0 ? { ok: true } : { ok: false, error: tooManyFailures(wait) };
  };

  // Once per counted failure while held, so at most one row per allowed guess; the lock stands if the row fails.
  const afterLoginFailed: AfterLoginFailedFunction = async ({ pk, reason, adminforth, extra }) => {
    if (reason === "user_not_found")
      await AdminForth.Utils.verifyPassword(String(extra?.body?.password ?? ""), await decoy);
    const held = limit.failed(extra);
    if (!held) return;
    const seconds = Math.ceil(held.waitMs / 1000);
    // Rotating made-up names would otherwise fill the append-only log; the typed name may be a password, so it is never printed.
    if (!pk) {
      console.log(
        logSafe(`sign-ins held back for a name no account has, from ${held.address ?? "no address"}, for ${seconds} s`),
      );
      return;
    }
    const recorded = await guardWithAudit(adminforth.resource("audit_events") as unknown as ConsoleAuditSink, {
      adminUser: { pk: LOGIN_LIMIT_ACTOR },
      action: "admin_users.login_throttled",
      targetType: "admin_user",
      targetId: String(pk),
      metadata: {
        ip: held.address,
        address_failures: held.addressFailures,
        account_failures: held.accountFailures,
        wait_seconds: seconds,
      },
    });
    if (!recorded.ok) console.error(`a sign-in limit on ${pk} was not audited`);
  };

  // First in the list: the two-factor plugin appends its own, which ends the list with a redirect.
  const beforeLoginConfirmation: BeforeLoginConfirmationFunction = async (input) => {
    if (input?.extra) limit.succeeded(input.extra);
    return { body: {} };
  };

  // Sessions start only after the code (twoFactor.ts), so this browser completed a full sign-in.
  const afterSessionCreated: AfterSessionCreatedFunction = async ({ pk, username, adminforth, extra }) => {
    // Best effort, as the held-back row: a sign-in changes nothing, and must still work to see why the trail is not.
    const role = await accountNamed(adminforth.resource("admin_users"), pk).then(
      (account) => account?.role ?? null,
      (error: unknown) => {
        console.error(`the role of ${pk} was not read for its sign-in row: ${reasonOf(error)}`);
        return null;
      },
    );
    const recorded = await guardWithAudit(adminforth.resource("audit_events") as unknown as ConsoleAuditSink, {
      adminUser: { pk, dbUser: { id: pk, email: username, role } },
      action: "admin_users.sign_in",
      targetType: "admin_user",
      targetId: pk ?? "",
    });
    if (!recorded.ok) console.error(`a sign-in of ${pk} was not audited`);
    if (!extra?.response) return;
    const value = adminforth.auth.issueJWT({ account: username, id: randomUUID() }, DEVICE_COOKIE, DEVICE_FOR / 1000);
    adminforth.auth.setCustomCookie({
      response: extra.response,
      payload: { name: DEVICE_COOKIE, value, httpOnly: true, expirySeconds: DEVICE_FOR / 1000 },
    });
  };

  return {
    beforeLoginAttempt: [beforeLoginAttempt],
    afterLoginFailed: [afterLoginFailed],
    beforeLoginConfirmation: [beforeLoginConfirmation],
    afterSessionCreated: [afterSessionCreated],
  };
}
