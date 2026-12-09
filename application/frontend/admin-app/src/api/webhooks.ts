import express from "express";
import { readFileSync } from "node:fs";
import AdminForth from "adminforth";
import { WEBHOOK_READ_KEYS } from "../permissions.js";
import {
  DELIVERY_FILTERS,
  deliveriesQuery,
  endpointsQuery,
  parseEndpointCommand,
  parseEventsCommand,
  parsePrivateAddressesCommand,
  registerEndpointRequest,
  updateEventsRequest,
  type DeliveryFilter,
  type Page,
  type PrivateAddresses,
  type WebhookCatalog,
  type WebhookEndpoint,
} from "../../custom/shared/webhooks.js";
import {
  disableWebhookEndpoint,
  registerWebhookEndpoint,
  replayWebhookDelivery,
  rotateWebhookEndpointSecret,
  send,
  setWebhookPrivateAddresses,
  updateWebhookEndpoint,
  webhookDeliveries,
  webhookEndpoints,
  webhookPrivateAddresses,
} from "./publicApi.js";
import { isUuid } from "./fiatless.js";
import { refused, route, type ConsoleRequest, type Parsed } from "./route.js";

// api/facts.json, which the backend's tests generate from its code (TestDocsFactsMatchTheCode); the image copies it too.
const FACTS = new URL("../../../../backend/api/facts.json", import.meta.url);
let catalog: WebhookCatalog | null = null;

/** The event types an endpoint may choose and the bounds the pages name, from the generated catalog, never a hand list. */
export function catalogOf(text: string): WebhookCatalog {
  const facts = JSON.parse(text) as Record<string, unknown> | null;
  const { webhook_event_types: types, webhook_endpoint_limit: limit, webhook_max_attempts: attempts } = facts ?? {};
  if (
    !Array.isArray(types) ||
    types.length === 0 ||
    !types.every((type) => typeof type === "string" && type !== "") ||
    !Number.isSafeInteger(limit) ||
    !Number.isSafeInteger(attempts)
  ) {
    throw new Error("api/facts.json names no webhook event types");
  }
  return { event_types: [...types], endpoint_limit: limit as number, max_attempts: attempts as number };
}

export const webhookCatalog = (): WebhookCatalog => (catalog ??= catalogOf(readFileSync(FACTS, "utf8")));

export const DELIVERY_PAGE = 10;

// The browser's query, read name by name: nothing else reaches the backend.
export function deliveriesRequest(query: unknown, events: readonly string[]): URLSearchParams | null {
  const { filter = "all", event = "", cursor = "", ...rest } = (query ?? {}) as Record<string, unknown>;
  if (Object.keys(rest).length > 0 || !DELIVERY_FILTERS.some((known) => known.id === filter)) return null;
  if (typeof event !== "string" || (event !== "" && event !== "endpoint.test" && !events.includes(event))) return null;
  if (typeof cursor !== "string" || cursor.length > 128) return null;
  return deliveriesQuery({ filter: filter as DeliveryFilter, event, cursor }, DELIVERY_PAGE);
}

const idOf = (req: ConsoleRequest): Parsed<string> =>
  isUuid(req.params?.id) ? { ok: true, value: req.params.id.toLowerCase() } : refused("Not an id");

// The proxy's service key names no person, so each change records the human first, then calls the backend. Whoever may
// change webhooks may also see them (WEBHOOK_READ_KEYS).
export function initWebhooksApi(app: express.Application, admin: AdminForth) {
  // The Webhooks page in one read: every active endpoint, the newest disabled ones, the catalog and the setting.
  route(app, admin, {
    method: "get",
    path: "/webhooks",
    key: WEBHOOK_READ_KEYS,
    handle: async ({ res }) => {
      let events: WebhookCatalog;
      try {
        events = webhookCatalog();
      } catch (error: unknown) {
        console.error(`webhook catalog: ${error instanceof Error ? error.message : String(error)}`);
        res.status(503).json({ error: "The event list is unavailable" });
        return;
      }
      const answers = await Promise.all([
        webhookEndpoints(endpointsQuery("active")),
        webhookEndpoints(endpointsQuery("disabled")),
        webhookPrivateAddresses(),
      ]);
      const refusal = answers.find((answer) => answer.status !== 200);
      if (refusal) {
        send(res, refusal);
        return;
      }
      const [active, disabled] = answers.slice(0, 2).map((answer) => answer.body as Page<WebhookEndpoint>);
      res.json({
        endpoints: [...active.rows, ...disabled.rows],
        more_disabled: disabled.next !== null,
        catalog: events,
        private_addresses: answers[2].body as PrivateAddresses,
      });
    },
  });

  route(app, admin, {
    method: "get",
    path: "/webhooks/deliveries",
    key: WEBHOOK_READ_KEYS,
    parse: (req) => {
      let query: URLSearchParams | null;
      try {
        query = deliveriesRequest(req.query, webhookCatalog().event_types);
      } catch {
        return refused("The event list is unavailable", 503);
      }
      return query === null ? refused("This page takes filter, event and cursor") : { ok: true, value: query };
    },
    handle: async ({ res, value }) => send(res, await webhookDeliveries(value)),
  });

  route(app, admin, {
    method: "post",
    path: "/webhooks/endpoints",
    key: "custom:webhooks.manage",
    parse: (req) => parseEndpointCommand(req.body),
    audit: (command) => ({
      action: "webhook_endpoint.register",
      targetType: "webhook_endpoint",
      targetId: command.url,
      after: { ...command },
    }),
    handle: async ({ res, value }) => send(res, await registerWebhookEndpoint(registerEndpointRequest(value))),
  });

  route(app, admin, {
    method: "post",
    path: "/webhooks/endpoints/:id/events",
    key: "custom:webhooks.manage",
    parse: (req) => {
      const id = idOf(req);
      if (!id.ok) return id;
      const parsed = parseEventsCommand(req.body);
      return parsed.ok ? { ok: true, value: { id: id.value, ...parsed.value } } : parsed;
    },
    audit: ({ id, events }) => ({
      action: "webhook_endpoint.update",
      targetType: "webhook_endpoint",
      targetId: id,
      after: { events },
    }),
    handle: async ({ res, value: { id, events } }) =>
      send(res, await updateWebhookEndpoint(id, updateEventsRequest({ events }))),
  });

  for (const [step, action, call] of [
    ["rotate-secret", "webhook_endpoint.rotate_secret", rotateWebhookEndpointSecret],
    ["disable", "webhook_endpoint.disable", disableWebhookEndpoint],
  ] as const) {
    route(app, admin, {
      method: "post",
      path: `/webhooks/endpoints/:id/${step}`,
      key: "custom:webhooks.manage",
      parse: idOf,
      audit: (id) => ({ action, targetType: "webhook_endpoint", targetId: id }),
      handle: async ({ res, value }) => send(res, await call(value)),
    });
  }

  // Owner 11-30: a failed or a delivered delivery is sent again as a new delivery of the same event.
  route(app, admin, {
    method: "post",
    path: "/webhooks/deliveries/:id/replay",
    key: "custom:webhooks.manage",
    parse: idOf,
    audit: (id) => ({ action: "webhook_delivery.replay", targetType: "webhook_delivery", targetId: id }),
    handle: async ({ res, value }) => send(res, await replayWebhookDelivery(value)),
  });

  // security_admin's alone by default (owner 11-23): it opens this server's own network to whatever a key registers.
  route(app, admin, {
    method: "post",
    path: "/webhooks/private-addresses",
    key: "custom:webhooks.private_addresses",
    parse: (req) => {
      const parsed = parsePrivateAddressesCommand(req.body);
      return parsed.ok
        ? { ok: true, value: { block_private_addresses: parsed.value.block, allowlist: parsed.value.allowlist } }
        : parsed;
    },
    audit: (request) => ({
      action: "webhook_private_addresses.configure",
      targetType: "webhook_private_addresses",
      targetId: "install",
      after: request,
    }),
    handle: async ({ res, value }) => send(res, await setWebhookPrivateAddresses(value)),
  });
}
