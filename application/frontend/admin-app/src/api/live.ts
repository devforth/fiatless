import type { IAdminForth, IWebSocketBroker, IWebSocketClient, KeyValueAdapter } from "adminforth";
import {
  LIVE_CHANNEL,
  LIVE_TOPICS,
  TOPIC_DEBOUNCE_MS,
  TOPIC_KEYS,
  liveTopicOf,
  liveTopicPath,
  topicsForTable,
  type LiveTopic,
} from "../../custom/shared/liveTopics.js";
import { can, permissionsForRole, sessionCan, type RoleStore } from "../permissions.js";
import { sessionIsLive } from "../sessionStore.js";
import { hasFactorOnRecord } from "../twoFactor.js";

// The part of pg's PoolClient the listener uses; the connector's pool is untyped.
interface ListenClient {
  query(sql: string): Promise<unknown>;
  on(event: "notification", listener: (message: { payload?: string }) => void): unknown;
  on(event: "error" | "end", listener: (error?: unknown) => void): unknown;
  release(destroy: boolean): void;
}

const FIRST_RETRY_MS = 1_000;
const MAX_RETRY_MS = 30_000;

// AdminForth's show page subscribes here, and AdminForth checks the record's show gate on every message it sends.
const SHOW_PAGE_PREFIX = "/showPage/";

const messageOf = (error: unknown) => (error instanceof Error ? error.message : String(error));

export interface LiveRelay {
  /** A (re)subscribing viewer may have missed changes while its socket was away: its pages refetch once. */
  resync(topic: string, adminUser: unknown): void;
}

const viewerOf = (adminUser: unknown): string | null => {
  const id = (adminUser as { dbUser?: { id?: unknown } } | null | undefined)?.dbUser?.id;
  return typeof id === "string" || typeof id === "number" ? String(id) : null;
};

// Relays console_changes to /live/<topic> with an empty message: pages refetch through their own gated routes.
export function initLiveUpdates(admin: IAdminForth, log: Pick<Console, "info" | "error"> = console): LiveRelay {
  const pool: { connect(): Promise<ListenClient> } = admin.resource("wallets").dataConnector.client;
  const pending = new Map<LiveTopic, ReturnType<typeof setTimeout>>();
  let failures = 0;

  // AdminForth re-authorizes each socket's user every 10 s but never re-checks a topic it joined: each signal asks again.
  const mayHear = (topic: LiveTopic) => async (viewer: unknown) =>
    TOPIC_KEYS[topic].some((key) => sessionCan(viewer, key));
  const publish = (topic: LiveTopic) =>
    (async () => admin.websocket.publish(liveTopicPath(topic), {}, mayHear(topic)))().catch((error: unknown) =>
      log.error(`Live updates: publishing ${topic} failed: ${messageOf(error)}`),
    );

  // Trailing and never pushed back: a table written every second would otherwise never publish.
  const changed = (payload: string | undefined) => {
    for (const topic of topicsForTable(tableOf(payload))) {
      if (pending.has(topic)) continue;
      pending.set(
        topic,
        setTimeout(() => {
          pending.delete(topic);
          void publish(topic);
        }, TOPIC_DEBOUNCE_MS[topic]),
      );
    }
  };

  const retry = (error: unknown) => {
    const delay = Math.min(FIRST_RETRY_MS * 2 ** failures, MAX_RETRY_MS);
    failures += 1;
    log.error(`Live updates: ${messageOf(error)}; reconnecting in ${delay / 1000} s`);
    setTimeout(() => void listen(), delay);
  };

  const listen = async (): Promise<void> => {
    let client: ListenClient;
    try {
      client = await pool.connect();
    } catch (error: unknown) {
      retry(error);
      return;
    }
    let lost = false;
    const drop = (error: unknown) => {
      if (lost) return;
      lost = true;
      // Destroyed, never returned: the pool would lend a LISTENing connection to ordinary queries.
      client.release(true);
      retry(error);
    };
    client.on("error", drop);
    client.on("end", () => drop(new Error("connection ended")));
    client.on("notification", (message) => changed(message.payload));
    try {
      await client.query(`LISTEN ${LIVE_CHANNEL}`);
    } catch (error: unknown) {
      drop(error);
      return;
    }
    if (lost) return;
    failures = 0;
    log.info(`Live updates: listening on ${LIVE_CHANNEL}`);
    // Whatever changed while nobody listened: every page refetches once.
    for (const topic of LIVE_TOPICS) void publish(topic);
  };

  void listen();

  return {
    resync(topicPath, adminUser) {
      const topic = liveTopicOf(topicPath);
      const viewer = viewerOf(adminUser);
      if (topic === null || viewer === null) return;
      // Only this viewer's sockets: another viewer's page has nothing to catch up on.
      setTimeout(() => {
        void (async () =>
          admin.websocket.publish(liveTopicPath(topic), {}, async (other) => viewerOf(other) === viewer))().catch(
          (error: unknown) => log.error(`Live updates: resyncing ${topic} failed: ${messageOf(error)}`),
        );
      }, TOPIC_DEBOUNCE_MS[topic]);
    },
  };
}

function tableOf(payload: string | undefined): string {
  try {
    const table = (JSON.parse(payload ?? "") as { t?: unknown } | null)?.t;
    return typeof table === "string" ? table : "";
  } catch {
    return "";
  }
}

// Anyone may open /admin/afws, and a socket with no session stays while it pings, each holding up to 1,000 topics:
// past this many such sockets a new one is closed, which the SPA retries after 2 s, not at once.
export const ANONYMOUS_SOCKETS = 500;

export function capAnonymousSockets(broker: Pick<IWebSocketBroker, "registerWsClient">, cap = ANONYMOUS_SOCKETS): void {
  const open = new Set<IWebSocketClient>();
  const register = broker.registerWsClient.bind(broker);
  broker.registerWsClient = (client) => {
    if (!client.adminUser) {
      if (open.size >= cap) return client.close();
      open.add(client);
      client.onClose(() => open.delete(client));
    }
    register(client);
  };
}

// The socket's user is up to 10 s old (AdminForth re-authorizes it on that beat): read the account and its grants now, uncached.
export function liveTopicAuth(
  storeFor: () => RoleStore,
  sessions: Pick<KeyValueAdapter, "get">,
  accountOf: (pk: string) => Promise<unknown>,
) {
  return async (topic: string, adminUser: unknown): Promise<boolean> => {
    if (!adminUser) return false;
    // Nor did the session plugin's check: a revoked session must not subscribe.
    if (!(await sessionIsLive(sessions, adminUser))) return false;
    // Nor the factor rule, nor the role: read the account now, as the socket's copy predates any reset or move since it connected.
    const account = (await accountOf(String((adminUser as { pk?: unknown }).pk))) as { role?: unknown } | null;
    if (!hasFactorOnRecord(account)) return false;
    if (topic.startsWith(SHOW_PAGE_PREFIX)) return true;
    // The two-factor dialog a write of this account's asks in (src/stepUp.ts): its own topics only.
    if (topic.startsWith(`/user2fa/${String((adminUser as { pk?: unknown }).pk)}/`)) return true;
    const live = liveTopicOf(topic);
    if (live === null) return false;
    const granted = new Set(await permissionsForRole(storeFor(), account?.role));
    return TOPIC_KEYS[live].some((key) => can(granted, key));
  };
}
