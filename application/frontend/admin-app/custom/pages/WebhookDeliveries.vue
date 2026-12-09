<template>
  <main class="console-page">
    <PageHeader title="Deliveries" kind="Webhook" />
    <div class="console-stack">
      <p role="status" class="sr-only">{{ live }}</p>
      <p v-if="!mayRead" class="s-muted m-0">Ask an administrator for access.</p>
      <section v-else aria-label="Webhook deliveries" class="s-card">
        <div role="group" aria-label="Filters" class="deliveries-filters">
          <Segmented v-model="filter" label="Status" :options="DELIVERY_FILTERS" />
          <label for="deliveries-event" class="sr-only">Event</label>
          <select id="deliveries-event" v-model="event" class="deliveries-pick">
            <option value="">All events</option>
            <option v-for="type in catalog?.event_types ?? []" :key="type" :value="type">{{ type }}</option>
            <option value="endpoint.test">endpoint.test</option>
          </select>
          <button v-if="filter !== 'all' || event" type="button" class="deliveries-clear" @click="clear">Clear</button>
        </div>
        <p v-if="state === 'loading'" role="status" class="deliveries-state s-muted">Loading…</p>
        <div v-else-if="state === 'error'" role="alert" class="deliveries-state">
          <p class="deliveries-error">
            <svg
              width="20"
              height="20"
              viewBox="0 0 24 24"
              fill="none"
              stroke="#FF8A80"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
              aria-hidden="true"
            >
              <path :d="ICONS.failed" /></svg
            ><span><span class="sr-only">Error: </span>Deliveries could not be read</span>
          </p>
          <button type="button" class="s-btn" @click="read()">Try again</button>
        </div>
        <p v-else-if="rows.length === 0" role="status" class="deliveries-state deliveries-empty s-muted">
          No deliveries match
        </p>
        <div v-else class="deliveries-scroll">
          <div role="table" aria-label="Webhook deliveries" class="deliveries-table">
            <div role="rowgroup">
              <div role="row" class="deliveries-grid deliveries-head">
                <span role="columnheader">Event</span>
                <span role="columnheader">Endpoint</span>
                <span role="columnheader">Status</span>
                <span role="columnheader" class="s-end">Attempts</span>
                <span role="columnheader" class="s-end">Last code</span>
                <span role="columnheader" class="s-end">When</span>
                <span role="columnheader"><span class="sr-only">Action</span></span>
                <span aria-hidden="true"></span>
              </div>
            </div>
            <div role="rowgroup">
              <template v-for="row in rows" :key="row.id">
                <div role="row" class="deliveries-grid deliveries-row">
                  <span role="rowheader" class="deliveries-event">
                    <button
                      type="button"
                      class="deliveries-go"
                      :aria-expanded="open === row.id ? 'true' : 'false'"
                      :aria-controls="`delivery-${row.id}`"
                      @click="open = open === row.id ? null : row.id"
                    >
                      <span class="deliveries-clip">{{ row.event.type }}</span>
                    </button>
                  </span>
                  <span role="cell" class="deliveries-ep deliveries-clip">{{ row.host }}</span>
                  <span role="cell" class="deliveries-st flex items-center"><StatusMark v-bind="row.mark" /></span>
                  <span role="cell" class="deliveries-num s-end s-num">{{ row.attempts }}</span>
                  <span role="cell" class="deliveries-num s-end s-num">{{ row.code }}</span>
                  <span role="cell" class="deliveries-when" :title="row.at">{{ row.ago }}</span>
                  <span role="cell" class="deliveries-act">
                    <button
                      v-if="row.again"
                      type="button"
                      class="s-btn deliveries-again"
                      :disabled="busy !== null"
                      :aria-busy="busy === row.id"
                      @click="sendAgain(row, $event)"
                    >
                      Send again<span class="sr-only">: {{ row.event.type }} to {{ row.host }}</span>
                    </button>
                    <span v-else-if="sent.has(row.id)" class="deliveries-sent s-muted"
                      ><svg
                        width="16"
                        height="16"
                        viewBox="0 0 24 24"
                        fill="none"
                        stroke="currentColor"
                        stroke-width="2"
                        stroke-linecap="round"
                        stroke-linejoin="round"
                        aria-hidden="true"
                      >
                        <path :d="ICONS.check" /></svg
                      >Sent again</span
                    >
                  </span>
                  <svg
                    class="s-chevron"
                    width="16"
                    height="16"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    stroke-width="2"
                    stroke-linecap="round"
                    stroke-linejoin="round"
                    aria-hidden="true"
                  >
                    <path :d="open === row.id ? ICONS.up : ICONS.down" />
                  </svg>
                </div>
                <div v-if="open === row.id" role="row">
                  <div :id="`delivery-${row.id}`" role="cell" class="deliveries-strip">
                    <dl class="deliveries-facts">
                      <div
                        v-for="fact in row.facts"
                        :key="fact.k"
                        class="deliveries-fact"
                        :class="{ 'deliveries-wide': fact.wide }"
                      >
                        <dt class="s-muted">{{ fact.k }}</dt>
                        <dd :class="fact.v === 'None' ? 's-muted' : 'font-semibold'">{{ fact.v }}</dd>
                      </div>
                    </dl>
                  </div>
                </div>
              </template>
            </div>
          </div>
        </div>
        <p v-if="failure" role="alert" class="deliveries-alert deliveries-pad s-bad">{{ failure }}</p>
        <div class="deliveries-pager">
          <p role="status" class="s-muted s-num m-0">{{ range }}</p>
          <div class="flex items-center gap-1">
            <button
              type="button"
              class="s-icon-btn"
              aria-label="Previous page"
              :disabled="cursors.length < 2 || state !== 'ready'"
              @click="turn(-1)"
            >
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path :d="ICONS.back" />
              </svg>
            </button>
            <button
              type="button"
              class="s-icon-btn"
              aria-label="Next page"
              :disabled="next === null || state !== 'ready'"
              @click="turn(1)"
            >
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path :d="ICONS.chevron" />
              </svg>
            </button>
          </div>
        </div>
      </section>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import PageHeader from "../components/PageHeader.vue";
import Segmented from "../components/Segmented.vue";
import StatusMark from "../components/StatusMark.vue";
import { can, canAny } from "../shared/can";
import { chainAge } from "../lib/chainStatus";
import { formatConsoleUtc } from "../shared/consoleDate";
import { consoleGet, consoleReply, errorMessageOf } from "../shared/api";
import {
  DELIVERY_FILTERS,
  WEBHOOK_DOORS,
  deliveryMark,
  hostOf,
  sendsAgain,
  type DeliveryFilter,
  type Page,
  type WebhookCatalog,
  type WebhookDelivery,
  type WebhookEndpoint,
} from "../shared/webhooks";

const ICONS = {
  failed: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6",
  check: "M5 12.5l4.5 4.5L19 7.5",
  back: "M14.5 6l-6 6 6 6",
  chevron: "M9.5 6l6 6-6 6",
  down: "M6 9.5l6 6 6-6",
  up: "M6 14.5l6-6 6 6",
};
const PAGE = 10;

// A routed page gets no adminUser prop, so read the store; this only decides rendering, the routes enforce the keys.
const core = useCoreStore();
const mayRead = computed(() => canAny(core.adminUser, Object.values(WEBHOOK_DOORS)));
const mayManage = computed(() => can(core.adminUser, WEBHOOK_DOORS.manage));

const state = ref<"loading" | "error" | "ready">("loading");
const catalog = ref<WebhookCatalog | null>(null);
const endpoints = ref<WebhookEndpoint[]>([]);
const deliveries = ref<WebhookDelivery[]>([]);
const filter = ref<DeliveryFilter>("all");
const event = ref("");
// The cursor of each page read so far; the last is the page shown.
const cursors = ref<string[]>([""]);
const next = ref<string | null>(null);
const open = ref<string | null>(null);
const busy = ref<string | null>(null);
const sent = ref(new Set<string>());
const failure = ref("");
const live = ref("");
const now = ref(Date.now());

const rows = computed(() =>
  deliveries.value.map((delivery) => {
    const endpoint = endpoints.value.find((candidate) => candidate.id === delivery.endpoint_id);
    const code = delivery.last_code === null ? "—" : String(delivery.last_code);
    const nextAttempt =
      delivery.next_attempt_at && ["pending", "delivering"].includes(delivery.status)
        ? formatConsoleUtc(delivery.next_attempt_at)
        : "None";
    return {
      ...delivery,
      code,
      mark: deliveryMark(delivery.status),
      host: endpoint ? hostOf(endpoint.url) : delivery.endpoint_id.slice(0, 8),
      ago: chainAge(delivery.created_at, now.value),
      at: formatConsoleUtc(delivery.created_at),
      again: mayManage.value && !sent.value.has(delivery.id) && sendsAgain(delivery, endpoint?.status === "active"),
      facts: [
        { k: "URL", v: endpoint?.url ?? delivery.endpoint_id, wide: true },
        { k: "Attempts", v: `${delivery.attempts} of ${catalog.value?.max_attempts ?? "—"}`, wide: false },
        { k: "Last code", v: delivery.last_code === null ? "None" : code, wide: false },
        { k: "Next attempt", v: nextAttempt, wide: false },
        { k: "Created", v: formatConsoleUtc(delivery.created_at), wide: false },
      ],
    };
  }),
);
type Row = (typeof rows.value)[number];
const range = computed(() => {
  const first = (cursors.value.length - 1) * PAGE + 1;
  return rows.value.length === 0 ? "None" : `${first}–${first + rows.value.length - 1}`;
});

const get = <T,>(path: string): Promise<T> => consoleGet<T>(`/${path}`);

// The endpoints name each delivery's host; read once, with the catalog the event filter lists.
async function readEndpoints() {
  const answer = await get<{ endpoints: WebhookEndpoint[]; catalog: WebhookCatalog }>("webhooks");
  endpoints.value = answer.endpoints;
  catalog.value = answer.catalog;
}

async function read() {
  if (!mayRead.value) return;
  const query = new URLSearchParams({
    filter: filter.value,
    event: event.value,
    cursor: cursors.value[cursors.value.length - 1],
  });
  try {
    if (!catalog.value) await readEndpoints();
    const page = await get<Page<WebhookDelivery>>(`webhooks/deliveries?${query}`);
    deliveries.value = page.rows;
    next.value = page.next;
    state.value = "ready";
  } catch {
    state.value = "error";
  } finally {
    now.value = Date.now();
  }
}

function restart() {
  cursors.value = [""];
  open.value = null;
  failure.value = "";
  void read();
}
watch([filter, event], restart);

function clear() {
  filter.value = "all";
  event.value = "";
}

function turn(step: 1 | -1) {
  if (step === 1 && next.value !== null) cursors.value = [...cursors.value, next.value];
  else if (step === -1 && cursors.value.length > 1) cursors.value = cursors.value.slice(0, -1);
  else return;
  open.value = null;
  void read();
}

// A new delivery of the same event; the one it came from stays as it was.
async function sendAgain(row: Row, click: MouseEvent) {
  if (busy.value !== null) return;
  busy.value = row.id;
  failure.value = "";
  const reply = await consoleReply("POST", `/webhooks/deliveries/${row.id}/replay`).catch((error: unknown) => ({
    ok: false,
    status: 0,
    body: { error: error instanceof Error ? error.message : "The console could not be reached" },
  }));
  busy.value = null;
  if (!reply.ok) {
    failure.value = errorMessageOf(reply.body, reply.status);
    return;
  }
  // The button goes with its click: a keyboard press hands the focus to the row's own button first.
  if (click.detail === 0)
    (click.currentTarget as HTMLElement | null)
      ?.closest('[role="row"]')
      ?.querySelector<HTMLButtonElement>("button")
      ?.focus();
  sent.value = new Set([...sent.value, row.id]);
  live.value = reply.status === 201 ? "Sent again." : "Already sent again.";
  if (cursors.value.length === 1) await read();
}

onMounted(() => void read());
</script>

<style scoped>
.deliveries-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  padding: 12px 16px;
}
.deliveries-pick {
  box-sizing: border-box;
  min-width: 0;
  height: 44px;
  padding: 0 8px 0 12px;
  border: 1px solid #2c3742;
  border-radius: 8px;
  background: #1c242d;
  color: #e9eef4;
  font: inherit;
  color-scheme: dark;
  cursor: pointer;
}
.deliveries-clear {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #6ba6ff;
  font: inherit;
  font-weight: 600;
  cursor: pointer;
}
.deliveries-clear:hover {
  color: #7fb3ff;
  text-decoration: underline;
}
.deliveries-state {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  margin: 0;
  padding: 12px 16px;
  border-top: 1px solid #212b35;
}
.deliveries-empty {
  justify-content: center;
}
.deliveries-error {
  flex: 1 1 260px;
  min-width: 0;
  margin: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  font-weight: 600;
}
.deliveries-scroll {
  overflow-x: auto;
}
.deliveries-table {
  min-width: 920px;
}
.deliveries-grid {
  display: grid;
  align-items: center;
  gap: 16px;
  grid-template-columns:
    minmax(0, 1.3fr) minmax(0, 1.2fr) minmax(0, 1fr) minmax(0, 0.6fr) minmax(0, 0.6fr) minmax(0, 0.7fr)
    132px 16px;
}
.deliveries-head {
  padding: 0 16px 8px;
  color: #9aa7b4;
}
.deliveries-row {
  position: relative;
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.deliveries-row:hover {
  background: #1c242d;
}
.deliveries-event {
  display: flex;
  min-width: 0;
}
/* The event is the row's button; the click area is the whole row, and Send again sits above it. */
.deliveries-go {
  display: inline-flex;
  align-items: center;
  min-width: 44px;
  max-width: 100%;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #e9eef4;
  font: inherit;
  font-weight: 500;
  text-align: left;
  cursor: pointer;
}
.deliveries-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.deliveries-clip {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.deliveries-when {
  text-align: right;
  color: #9aa7b4;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.deliveries-act {
  display: flex;
  justify-content: flex-end;
  min-width: 0;
}
.deliveries-again {
  position: relative;
  z-index: 1;
}
.deliveries-sent {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-height: 44px;
  white-space: nowrap;
}
.deliveries-strip {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 4px 16px 16px;
}
.deliveries-facts {
  margin: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 16px 24px;
}
.deliveries-fact {
  flex: 0 1 160px;
  min-width: 0;
}
.deliveries-fact dd {
  margin: 0;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
.deliveries-wide {
  flex: 1 1 100%;
}
.deliveries-alert {
  margin: 0;
}
.deliveries-pad {
  padding: 12px 16px;
  border-top: 1px solid #212b35;
}
.deliveries-pager {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 4px 8px 4px 16px;
  border-top: 1px solid #212b35;
}
@media (max-width: 819px) {
  /* Rows take two lines; the heads, the codes and the ages go. */
  .deliveries-table {
    min-width: 0;
  }
  .deliveries-head {
    display: none;
  }
  .deliveries-row.deliveries-grid {
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 2px 12px;
    padding: 8px 16px;
  }
  .deliveries-num,
  .deliveries-row .deliveries-when,
  .deliveries-row > .s-chevron {
    display: none;
  }
  .deliveries-event {
    grid-area: 1 / 1;
  }
  .deliveries-ep {
    grid-area: 2 / 1;
    padding-bottom: 8px;
    color: #9aa7b4;
  }
  .deliveries-st {
    grid-area: 1 / 2;
    justify-self: end;
  }
  .deliveries-act {
    grid-area: 2 / 2;
    justify-self: end;
  }
}
</style>
