// The Webhooks pages' rules: endpoints and their events, deliveries, and the private addresses webhooks may reach.
// The page, the console route and the adapter run these same checks.
import { formatConsoleUtc } from "./consoleDate.js";

export const WEBHOOK_DOORS = {
  read: "custom:webhooks.read",
  manage: "custom:webhooks.manage",
  privateAddresses: "custom:webhooks.private_addresses",
} as const;

/** An endpoint in the console's words; secret only in the answer that made it or rotated it. */
export type WebhookEndpoint = {
  id: string;
  url: string;
  description: string | null;
  status: string;
  events: string[] | null;
  created_at: string;
  secret?: string;
};
export type WebhookDelivery = {
  id: string;
  endpoint_id: string;
  status: string;
  attempts: number;
  last_code: number | null;
  last_error: string | null;
  next_attempt_at: string | null;
  created_at: string;
  event: { id: string; type: string };
};
export type Page<T> = { rows: T[]; next: string | null };
export type PrivateAddresses = { block: boolean; allowlist: string[] };
/** api/facts.json's catalog: the event types, and the bounds the page names. */
export type WebhookCatalog = { event_types: string[]; endpoint_limit: number; max_attempts: number };

// ---- Events ----

// A type's first word names its group; one a later release adds under a new word lands in Other, never lost.
const GROUPS: Record<string, string> = {
  transaction: "Payments",
  held_payment: "Payments",
  payout: "Payouts",
  wallet: "Addresses",
};

export function eventGroups(types: readonly string[]): { label: string; types: string[] }[] {
  const groups = new Map<string, string[]>();
  for (const label of [...Object.values(GROUPS), "Other"]) groups.set(label, []);
  for (const type of types) groups.get(GROUPS[type.split(".")[0]] ?? "Other")!.push(type);
  return [...groups].filter(([, members]) => members.length > 0).map(([label, members]) => ({ label, types: members }));
}

/** What a picker holds: every type, or the chosen ones. */
export type EventChoice = { all: boolean; picks: string[] };

export const choiceOf = (events: readonly string[] | null): EventChoice => ({
  all: events === null,
  picks: [...(events ?? [])],
});

export const NO_EVENT = "Choose an event";

/** The endpoint's events from a choice, in the catalog's order; an empty choice is refused, as the backend refuses it. */
export function eventsOf(
  choice: EventChoice,
  catalog: readonly string[],
): { ok: true; events: string[] | null } | { ok: false; error: string } {
  if (choice.all) return { ok: true, events: null };
  const events = catalog.filter((type) => choice.picks.includes(type));
  return events.length === 0 ? { ok: false, error: NO_EVENT } : { ok: true, events };
}

/** A group's box: every type ticked, some, or none. */
export function groupState(choice: EventChoice, types: readonly string[]): "true" | "mixed" | "false" {
  const got = types.filter((type) => choice.picks.includes(type)).length;
  return got === types.length ? "true" : got > 0 ? "mixed" : "false";
}

/** A full group clears; any other fills. */
export function flipGroup(choice: EventChoice, types: readonly string[]): EventChoice {
  const rest = choice.picks.filter((type) => !types.includes(type));
  return { all: choice.all, picks: groupState(choice, types) === "true" ? rest : [...rest, ...types] };
}

export function flipEvent(choice: EventChoice, type: string): EventChoice {
  return {
    all: choice.all,
    picks: choice.picks.includes(type) ? choice.picks.filter((pick) => pick !== type) : [...choice.picks, type],
  };
}

/** Picks made and then hidden again by All events are no change. */
export function choiceChanged(
  choice: EventChoice,
  events: readonly string[] | null,
  catalog: readonly string[],
): boolean {
  const kept = choiceOf(events);
  if (choice.all !== kept.all) return true;
  return (
    !choice.all &&
    catalog.filter((type) => choice.picks.includes(type)).join(" ") !==
      catalog.filter((type) => kept.picks.includes(type)).join(" ")
  );
}

export const eventsWord = (events: readonly string[] | null) =>
  events === null ? "All events" : `${events.length} ${events.length === 1 ? "event" : "events"}`;

// ---- Endpoints ----

const MAX_URL = 2048;
const MAX_DESCRIPTION = 255;

// The backend's own rules (repositories/webhook_endpoints.go) decide; this refuses what they surely refuse.
export function endpointUrlError(url: string): string {
  let parsed: URL;
  try {
    parsed = new URL(url);
  } catch {
    return "Enter an http or https URL";
  }
  if (!["http:", "https:"].includes(parsed.protocol) || url.length > MAX_URL) return "Enter an http or https URL";
  if (parsed.username || parsed.password) return "Remove the user name and password";
  if (parsed.hash || url.includes("#")) return "Remove the part after #";
  return "";
}

/** Plain http: the body crosses unencrypted, which the page says beside the endpoint. */
export const unencrypted = (url: string) => /^http:\/\//i.test(url);

export function hostOf(url: string): string {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
}

/** The endpoint the console registers. */
export type EndpointCommand = { url: string; description: string; events: string[] | null };

/**
 * The trust boundary: a URL, a description of at most 255 characters once trimmed, and a non-empty list of distinct
 * event types or null. The backend also refuses a description holding a control, format, line or paragraph separator,
 * or replacement character.
 */
export function parseEndpointCommand(
  body: unknown,
): { ok: true; value: EndpointCommand } | { ok: false; error: string } {
  if (body === null || typeof body !== "object" || Array.isArray(body))
    return { ok: false, error: "This request takes a JSON object" };
  const { url, description = "", events = null, ...rest } = body as Record<string, unknown>;
  if (Object.keys(rest).length > 0) return { ok: false, error: "This request takes url, description and events" };
  if (typeof url !== "string" || endpointUrlError(url.trim()) !== "")
    return { ok: false, error: "Enter an http or https URL" };
  if (typeof description !== "string" || [...description.trim()].length > MAX_DESCRIPTION) {
    return { ok: false, error: `A description holds at most ${MAX_DESCRIPTION} characters` };
  }
  const listed = parseEvents(events);
  if (!listed.ok) return listed;
  return { ok: true, value: { url: url.trim(), description: description.trim(), events: listed.events } };
}

/** An events change: a non-empty list of distinct types, or null for every type. */
export function parseEventsCommand(
  body: unknown,
): { ok: true; value: { events: string[] | null } } | { ok: false; error: string } {
  if (body === null || typeof body !== "object" || Array.isArray(body))
    return { ok: false, error: "This request takes a JSON object" };
  const { events, ...rest } = body as Record<string, unknown>;
  if (Object.keys(rest).length > 0 || events === undefined) return { ok: false, error: "This request takes events" };
  const listed = parseEvents(events);
  return listed.ok ? { ok: true, value: { events: listed.events } } : listed;
}

function parseEvents(events: unknown): { ok: true; events: string[] | null } | { ok: false; error: string } {
  if (events === null) return { ok: true, events: null };
  if (!Array.isArray(events) || !events.every((type) => typeof type === "string" && type !== "")) {
    return { ok: false, error: "events is a list of event types, or null for every type" };
  }
  if (events.length === 0) return { ok: false, error: NO_EVENT };
  if (new Set(events).size !== events.length) return { ok: false, error: "Each event once" };
  return { ok: true, events: [...events] };
}

/** RegisterWebhookEndpointRequest: an empty description is left out, as a new endpoint has none. */
export function registerEndpointRequest(command: EndpointCommand) {
  return command.description === ""
    ? { url: command.url, events: command.events }
    : { url: command.url, description: command.description, events: command.events };
}

export const updateEventsRequest = (command: { events: string[] | null }) => ({ events: command.events });

export const endpointCreated = (at: string) => formatConsoleUtc(at).replace(/, \d\d:\d\d UTC$/, "");

/** Every endpoint the Webhooks page lists: all active ones (at most the cap, one page), then the newest disabled. */
export const endpointsQuery = (status: "active" | "disabled") => new URLSearchParams({ status, limit: "100" });

// ---- Deliveries ----

export type DeliveryFilter = "all" | "delivered" | "retrying" | "failed";
export const DELIVERY_FILTERS: { id: DeliveryFilter; label: string }[] = [
  { id: "all", label: "All" },
  { id: "delivered", label: "Delivered" },
  { id: "retrying", label: "Retrying" },
  { id: "failed", label: "Failed" },
];

// The backend's statuses as the page names them; one being sent is still retrying, a superseded one was never sent.
const DELIVERY_MARKS: Record<string, { word: string; tone: "good" | "warn" | "bad" | "ok"; icon?: "idle" }> = {
  delivered: { word: "Delivered", tone: "good" },
  pending: { word: "Retrying", tone: "warn" },
  delivering: { word: "Retrying", tone: "warn" },
  failed: { word: "Failed", tone: "bad" },
  superseded: { word: "Skipped", tone: "ok", icon: "idle" },
};

export const deliveryMark = (status: string) =>
  DELIVERY_MARKS[status] ?? { word: status, tone: "ok" as const, icon: "idle" as const };

/** A filter's status query: Retrying is what waits for its next attempt. */
export const deliveryStatus = (filter: DeliveryFilter): string | null =>
  filter === "all" ? null : filter === "retrying" ? "pending" : filter;

/** A failed or a delivered delivery may be sent again, to an endpoint still active. */
export const sendsAgain = (delivery: Pick<WebhookDelivery, "status">, endpointActive: boolean) =>
  endpointActive && (delivery.status === "failed" || delivery.status === "delivered");

/** The query the deliveries page sends; only known names, each checked. */
export function deliveriesQuery(
  input: { filter: DeliveryFilter; event: string; cursor: string },
  limit: number,
): URLSearchParams {
  const query = new URLSearchParams({ limit: String(limit) });
  const status = deliveryStatus(input.filter);
  if (status) query.set("status", status);
  if (input.event) query.set("event_type", input.event);
  if (input.cursor) query.set("cursor", input.cursor);
  return query;
}

// ---- Private addresses ----

const IPV4 = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?:\/(\d{1,2}))?$/;
const IPV6 = /^[0-9a-f:]+(?:\.\d{1,3}){0,3}(?:\/(\d{1,3}))?$/i;

/** An address or a CIDR range, as the backend reads one; it names an unmasked range itself. */
export function allowlistEntryError(entry: string, list: readonly string[]): string {
  const v4 = IPV4.exec(entry);
  const ok = v4
    ? v4.slice(1, 5).every((part) => Number(part) <= 255) && (v4[5] === undefined || Number(v4[5]) <= 32)
    : entry.includes(":") && IPV6.test(entry) && Number(IPV6.exec(entry)?.[1] ?? 0) <= 128;
  if (!ok) return "Enter an IP address or CIDR range";
  if (list.some((kept) => shownEntry(kept) === shownEntry(entry))) return "Already in the list";
  return "";
}

/** One address reads without its /32 or /128. */
export const shownEntry = (entry: string) => entry.toLowerCase().replace(entry.includes(":") ? /\/128$/ : /\/32$/, "");

/** An empty allowed list admits nothing private, so it saves as blocked; the list is kept for the next time. */
export function privateAddressesRequest(setting: PrivateAddresses, saved: PrivateAddresses) {
  const block = setting.block || setting.allowlist.length === 0;
  return {
    block_private_addresses: block,
    allowlist: setting.allowlist.length > 0 ? [...setting.allowlist] : [...saved.allowlist],
  };
}

export function parsePrivateAddressesCommand(
  body: unknown,
): { ok: true; value: PrivateAddresses } | { ok: false; error: string } {
  const refused = { ok: false as const, error: "This request takes block_private_addresses and allowlist" };
  if (body === null || typeof body !== "object" || Array.isArray(body)) return refused;
  const { block_private_addresses: block, allowlist, ...rest } = body as Record<string, unknown>;
  if (
    Object.keys(rest).length > 0 ||
    typeof block !== "boolean" ||
    !Array.isArray(allowlist) ||
    allowlist.length > 100 ||
    !allowlist.every((entry) => typeof entry === "string" && entry.trim() !== "")
  )
    return refused;
  return { ok: true, value: { block, allowlist: allowlist.map((entry) => entry.trim()) } };
}
