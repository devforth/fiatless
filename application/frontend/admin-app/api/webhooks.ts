import express from "express";
import { readFileSync } from "node:fs";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { WEBHOOK_READ_KEYS, sessionCan } from "../permissions.js";
import {
  DELIVERY_FILTERS, WEBHOOK_DOORS, deliveriesQuery, endpointsQuery, parseEndpointCommand, parseEventsCommand,
  parsePrivateAddressesCommand, registerEndpointRequest, updateEventsRequest, type DeliveryFilter, type Page, type PrivateAddresses,
  type WebhookCatalog, type WebhookEndpoint,
} from "../custom/webhooks.js";
import {
  disableWebhookEndpoint, registerWebhookEndpoint, replayWebhookDelivery, rotateWebhookEndpointSecret, send,
  setWebhookPrivateAddresses, updateWebhookEndpoint, webhookDeliveries, webhookEndpoints, webhookPrivateAddresses,
} from "./publicApi.js";
import { CONSOLE_API_BASE, isUuid, requireAction } from "./fiatless.js";

type Handler = (req: IAdminUserExpressRequest, res: express.Response) => Promise<void>;

// api/facts.json, which the backend's tests generate from its code (TestDocsFactsMatchTheCode); the image copies it too.
const FACTS = new URL("../../../backend/api/facts.json", import.meta.url);
let catalog: WebhookCatalog | null = null;

/** The event types an endpoint may choose and the bounds the pages name, from the generated catalog, never a hand list. */
export function catalogOf(text: string): WebhookCatalog {
  const facts = JSON.parse(text) as Record<string, unknown> | null;
  const { webhook_event_types: types, webhook_endpoint_limit: limit, webhook_max_attempts: attempts } = facts ?? {};
  if (!Array.isArray(types) || types.length === 0 || !types.every((type) => typeof type === "string" && type !== "") ||
    !Number.isSafeInteger(limit) || !Number.isSafeInteger(attempts)) {
    throw new Error("api/facts.json names no webhook event types");
  }
  return { event_types: [...types], endpoint_limit: limit as number, max_attempts: attempts as number };
}

export const webhookCatalog = (): WebhookCatalog => (catalog ??= catalogOf(readFileSync(FACTS, "utf8")));

// Whoever may change webhooks may also see them.
function requireAnyRead(handler: Handler): Handler {
  return async (req, res) => {
    if (!WEBHOOK_READ_KEYS.some((key) => sessionCan(req.adminUser, key))) {
      res.status(403).json({ error: `Your role does not hold ${WEBHOOK_DOORS.read}` });
      return;
    }
    await handler(req, res);
  };
}

export const DELIVERY_PAGE = 10;

// The browser's query, read name by name: nothing else reaches the backend.
export function deliveriesRequest(query: unknown, events: readonly string[]): URLSearchParams | null {
  const { filter = "all", event = "", cursor = "", ...rest } = (query ?? {}) as Record<string, unknown>;
  if (Object.keys(rest).length > 0 || !DELIVERY_FILTERS.some((known) => known.id === filter)) return null;
  if (typeof event !== "string" || (event !== "" && event !== "endpoint.test" && !events.includes(event))) return null;
  if (typeof cursor !== "string" || cursor.length > 128) return null;
  return deliveriesQuery({ filter: filter as DeliveryFilter, event, cursor }, DELIVERY_PAGE);
}

// The proxy's service key names no person, so each change records the human first, then calls the backend.
export function initWebhooksApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const audited = async (req: IAdminUserExpressRequest, res: express.Response, entry: {
    action: string; targetType: string; targetId: string; after?: Record<string, unknown>;
  }): Promise<boolean> => {
    // Secrets ride on these answers, so nothing caches them.
    res.setHeader("Cache-Control", "no-store");
    const recorded = await guardWithAudit(auditEvents(), { adminUser: req.adminUser as never, ...entry });
    if (!recorded.ok) res.status(503).json({ error: recorded.error });
    return recorded.ok;
  };
  const idOf = (req: IAdminUserExpressRequest, res: express.Response): string | null => {
    const id = (req as unknown as express.Request).params?.id;
    if (isUuid(id)) return id.toLowerCase();
    res.status(400).json({ error: "Not an id" });
    return null;
  };

  // The Webhooks page in one read: every active endpoint, the newest disabled ones, the catalog and the setting.
  app.get(
    `${CONSOLE_API_BASE}/webhooks`,
    admin.express.authorize(
      requireAnyRead(async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        let events: WebhookCatalog;
        try {
          events = webhookCatalog();
        } catch (error: unknown) {
          console.error(`webhook catalog: ${error instanceof Error ? error.message : String(error)}`);
          res.status(503).json({ error: "The event list is unavailable" });
          return;
        }
        const answers = await Promise.all([
          webhookEndpoints(endpointsQuery("active")), webhookEndpoints(endpointsQuery("disabled")), webhookPrivateAddresses(),
        ]);
        const refused = answers.find((answer) => answer.status !== 200);
        if (refused) {
          send(res, refused);
          return;
        }
        const [active, disabled] = answers.slice(0, 2).map((answer) => answer.body as Page<WebhookEndpoint>);
        res.json({
          endpoints: [...active.rows, ...disabled.rows],
          more_disabled: disabled.next !== null,
          catalog: events,
          private_addresses: answers[2].body as PrivateAddresses,
        });
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/webhooks/deliveries`,
    admin.express.authorize(
      requireAnyRead(async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        let query: URLSearchParams | null;
        try {
          query = deliveriesRequest((req as unknown as express.Request).query, webhookCatalog().event_types);
        } catch {
          res.status(503).json({ error: "The event list is unavailable" });
          return;
        }
        if (query === null) {
          res.status(400).json({ error: "This page takes filter, event and cursor" });
          return;
        }
        send(res, await webhookDeliveries(query));
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/webhooks/endpoints`,
    admin.express.authorize(
      requireAction("custom:webhooks.manage", async (req, res) => {
        const parsed = parseEndpointCommand((req as unknown as express.Request).body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const command = parsed.value;
        if (!(await audited(req, res, { action: "webhook_endpoint.register", targetType: "webhook_endpoint", targetId: command.url,
          after: { ...command } }))) return;
        send(res, await registerWebhookEndpoint(registerEndpointRequest(command)));
      }),
    ),
  );

  app.post(
    `${CONSOLE_API_BASE}/webhooks/endpoints/:id/events`,
    admin.express.authorize(
      requireAction("custom:webhooks.manage", async (req, res) => {
        const id = idOf(req, res);
        if (id === null) return;
        const parsed = parseEventsCommand((req as unknown as express.Request).body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        if (!(await audited(req, res, { action: "webhook_endpoint.update", targetType: "webhook_endpoint", targetId: id,
          after: { ...parsed.value } }))) return;
        send(res, await updateWebhookEndpoint(id, updateEventsRequest(parsed.value)));
      }),
    ),
  );

  for (const [step, action, call] of [
    ["rotate-secret", "webhook_endpoint.rotate_secret", rotateWebhookEndpointSecret],
    ["disable", "webhook_endpoint.disable", disableWebhookEndpoint],
  ] as const) {
    app.post(
      `${CONSOLE_API_BASE}/webhooks/endpoints/:id/${step}`,
      admin.express.authorize(
        requireAction("custom:webhooks.manage", async (req, res) => {
          const id = idOf(req, res);
          if (id === null || !(await audited(req, res, { action, targetType: "webhook_endpoint", targetId: id }))) return;
          send(res, await call(id));
        }),
      ),
    );
  }

  // Owner 11-30: a failed or a delivered delivery is sent again as a new delivery of the same event.
  app.post(
    `${CONSOLE_API_BASE}/webhooks/deliveries/:id/replay`,
    admin.express.authorize(
      requireAction("custom:webhooks.manage", async (req, res) => {
        const id = idOf(req, res);
        if (id === null || !(await audited(req, res, { action: "webhook_delivery.replay", targetType: "webhook_delivery", targetId: id }))) {
          return;
        }
        send(res, await replayWebhookDelivery(id));
      }),
    ),
  );

  // security_admin's alone by default (owner 11-23): it opens this server's own network to whatever a key registers.
  app.post(
    `${CONSOLE_API_BASE}/webhooks/private-addresses`,
    admin.express.authorize(
      requireAction("custom:webhooks.private_addresses", async (req, res) => {
        const parsed = parsePrivateAddressesCommand((req as unknown as express.Request).body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const request = { block_private_addresses: parsed.value.block, allowlist: parsed.value.allowlist };
        if (!(await audited(req, res, { action: "webhook_private_addresses.configure", targetType: "webhook_private_addresses",
          targetId: "install", after: request }))) return;
        send(res, await setWebhookPrivateAddresses(request));
      }),
    ),
  );
}
