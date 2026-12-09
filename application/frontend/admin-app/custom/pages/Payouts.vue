<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates
      :topics="['payouts']"
      @change="
        load();
        readSends();
      "
    />
    <PageHeader title="Payouts">
      <template v-if="mayCreate || (mayHold && sends)" #actions>
        <ReasonDoor
          v-if="mayHold && sends"
          label="Hold sends"
          as="switch"
          :switch-on="sends.held"
          path="/payout-sends"
          :body="{ held: !sends.held }"
          :title="sends.held ? 'Release payout sends?' : 'Hold every payout send?'"
          :note="sends.held ? RELEASE_NOTE : HOLD_NOTE"
          :confirm="sends.held ? 'Release sends' : 'Hold sends'"
          :done="sends.held ? 'Sends released' : 'Sends held'"
          @done="readSends"
        />
        <RouterLink v-if="mayCreate && createsPayouts" to="/resource/withdrawals/create" class="s-btn payouts-new">
          <svg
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
            <path d="M12 5v14M5 12h14" />
          </svg>
          New payout
        </RouterLink>
      </template>
    </PageHeader>
    <div class="console-stack">
      <PayoutKeyLine v-if="mayCreate && createsPayouts === false" />
      <p v-if="sends?.held" role="status" class="m-0 flex flex-wrap items-center gap-2">
        <StatusMark tone="warn" word="Sends on hold" strong />
        <span>{{ heldLine }}</span>
      </p>
      <section aria-label="Payouts" class="s-card">
        <div class="payouts-bar">
          <div class="payouts-search">
            <label for="payouts-q" class="sr-only">Search payouts</label>
            <svg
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
              <path d="M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM20 20l-3.8-3.8" />
            </svg>
            <input
              id="payouts-q"
              v-model="search"
              type="search"
              class="s-field"
              :placeholder="canReadDestination ? 'Reference, address or ID' : 'Reference or ID'"
              autocomplete="off"
              spellcheck="false"
            />
          </div>
          <Segmented
            label="Status"
            :options="[...STATUS_TABS]"
            :model-value="query.status"
            @update:model-value="(status) => pick({ status })"
          />
          <button
            type="button"
            class="s-btn payouts-filters"
            :aria-expanded="filtersOpen ? 'true' : 'false'"
            aria-controls="payouts-filters"
            @click="filtersOpen = !filtersOpen"
          >
            <svg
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
              <path d="M4 6h16M7 12h10M10 18h4" />
            </svg>
            <span>Filters</span>
            <span v-if="on" class="s-num">{{ on }}<span class="sr-only"> on</span></span>
          </button>
        </div>

        <div v-if="filtersOpen" id="payouts-filters" class="s-rule">
          <div v-if="networks.length" class="payouts-filter">
            <p class="payouts-filter-name">Network</p>
            <Segmented
              label="Network"
              :options="[{ id: 'all', label: 'All' }, ...networks]"
              :model-value="query.network"
              @update:model-value="(network) => pick({ network })"
            />
          </div>
          <div class="payouts-filter">
            <p class="payouts-filter-name">Created</p>
            <div class="flex flex-wrap items-center gap-2">
              <label for="payouts-from" class="sr-only">Created from</label>
              <input
                id="payouts-from"
                type="date"
                class="s-field payouts-day"
                :value="query.from"
                @change="pick({ from: dayOf($event) })"
              />
              <span aria-hidden="true" class="s-muted">to</span>
              <label for="payouts-to" class="sr-only">Created to</label>
              <input
                id="payouts-to"
                type="date"
                class="s-field payouts-day"
                :value="query.to"
                @change="pick({ to: dayOf($event) })"
              />
            </div>
            <button
              v-if="on"
              type="button"
              class="s-link payouts-clear"
              @click="pick({ network: 'all', from: '', to: '' })"
            >
              Clear
            </button>
          </div>
        </div>

        <div class="payouts-scroll">
          <div class="payouts-table">
            <div class="payouts-grid payouts-head s-rule">
              <template v-for="head in heads" :key="head.field">
                <button
                  v-if="head.sortable"
                  type="button"
                  class="payouts-sort"
                  :class="{ 's-end': head.end }"
                  @click="sortBy(head.field)"
                >
                  <span>{{ head.label }}</span><span class="sr-only">{{ head.sr }}</span>
                  <svg
                    v-if="head.on"
                    width="14"
                    height="14"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    stroke-width="2"
                    stroke-linecap="round"
                    stroke-linejoin="round"
                    aria-hidden="true"
                    class="flex-none"
                  >
                    <path :d="query.sort.up ? 'M12 19V5M6 11l6-6 6 6' : 'M12 5v14M6 13l6 6 6-6'" />
                  </svg>
                </button>
                <span v-else class="payouts-sort" :class="{ 's-end': head.end }">{{ head.label }}</span>
              </template>
              <span aria-hidden="true"></span>
            </div>
            <ul role="list" aria-label="Payouts" class="payouts-rows">
              <li v-for="row in rows" :key="row.id" class="s-rule">
                <button
                  type="button"
                  class="s-row payouts-grid payouts-row"
                  :aria-expanded="opened === row.id ? 'true' : 'false'"
                  :aria-controls="`payout-${row.id}`"
                  @click="opened = opened === row.id ? null : row.id"
                >
                  <span class="payouts-ref">{{ row.ref }}</span>
                  <span class="payouts-net"
                    ><ChainDot :chain="row.chain" small /><span class="truncate">{{ row.network }}</span></span
                  >
                  <span class="payouts-to" :class="{ 's-muted': !row.toFull }"
                    ><span class="sr-only">To </span>{{ row.to }}</span
                  >
                  <span class="payouts-state"
                    ><StatusMark :tone="row.tone" :icon="row.icon" :word="row.word" /><span
                      v-if="row.reason"
                      class="sr-only"
                      >: {{ row.reason }}</span
                    ></span
                  >
                  <span class="payouts-amount">{{ row.amount }}</span>
                  <span class="payouts-when" :title="row.at">{{ row.ago }}</span>
                  <svg
                    width="16"
                    height="16"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    stroke-width="2"
                    stroke-linecap="round"
                    stroke-linejoin="round"
                    aria-hidden="true"
                    class="s-chevron"
                  >
                    <path :d="opened === row.id ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
                  </svg>
                </button>
                <div v-if="opened === row.id" :id="`payout-${row.id}`" class="payouts-panel">
                  <dl>
                    <div v-if="row.reason" class="payouts-why">
                      <dt class="sr-only">Reason</dt>
                      <dd :class="`s-${row.tone}`">{{ row.reason }}</dd>
                    </div>
                    <div>
                      <dt>To</dt>
                      <dd>
                        <CopyValue v-if="row.toFull" :value="row.toFull" :shown="row.to" what="address" /><span
                          v-else
                          class="s-muted font-normal"
                          >Withheld</span
                        >
                      </dd>
                    </div>
                    <div>
                      <dt>Payout ID</dt>
                      <dd><CopyValue :value="row.id" :shown="row.idShort" what="payout ID" /></dd>
                    </div>
                    <div>
                      <dt>Fee</dt>
                      <dd>{{ row.fee }}</dd>
                    </div>
                    <div>
                      <dt>Created</dt>
                      <dd>{{ row.at }}</dd>
                    </div>
                  </dl>
                  <RouterLink v-if="mayOpen" :to="row.href" class="s-link">
                    Open payout
                    <svg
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
                      <path d="M9.5 6l6 6-6 6" />
                    </svg>
                  </RouterLink>
                </div>
              </li>
            </ul>
          </div>
        </div>

        <p v-if="error" role="alert" class="payouts-empty s-rule s-bad">{{ error }}</p>
        <div v-else-if="loaded && total === 0" class="payouts-empty s-rule">
          <p class="m-0 font-semibold">{{ filtered ? "No payouts match" : "No payouts yet" }}</p>
          <button v-if="filtered" type="button" class="s-btn" @click="reset">Clear filters</button>
        </div>

        <div class="payouts-foot s-rule">
          <p role="status" class="s-muted s-num m-0">{{ loaded ? page.range : "" }}</p>
          <div class="flex items-center gap-1">
            <button type="button" class="s-icon-btn" aria-label="Previous page" :disabled="page.first" @click="go(-1)">
              <svg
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
                <path d="M14.5 6l-6 6 6 6" />
              </svg>
            </button>
            <button type="button" class="s-icon-btn" aria-label="Next page" :disabled="page.last" @click="go(1)">
              <svg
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
                <path d="M9.5 6l6 6-6 6" />
              </svg>
            </button>
          </div>
        </div>
      </section>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import ChainDot from "../components/ChainDot.vue";
import CopyValue from "../components/CopyValue.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import PayoutKeyLine from "../components/PayoutKeyLine.vue";
import ReasonDoor from "../components/ReasonDoor.vue";
import Segmented from "../components/Segmented.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { networkTitle } from "../shared/chainHue";
import {
  DEFAULT_SORT,
  PAGE_SIZE,
  STATUS_TABS,
  filtersOn,
  pageOf,
  payoutFilters,
  payoutRow,
  payoutSort,
  sortHeads,
  type ListQuery,
  type SortField,
} from "../lib/payoutList";
import { consoleCatalog } from "../lib/catalogData";
import { HOLD_SENDS_DOOR, type PayoutSends } from "../shared/consoleDoors";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { consoleGet, consoleReply } from "../shared/api";
import { keyCreatesPayouts } from "../shared/payoutKey";

const core = useCoreStore();
const route = useRoute();
// The routes and the resource gates enforce these; here they only decide what is drawn and asked for.
const mayCreate = computed(() => can(core.adminUser, "custom:withdrawals.create"));
const mayOpen = computed(() => can(core.adminUser, "withdrawals:show"));
const mayHold = computed(() => can(core.adminUser, HOLD_SENDS_DOOR));
const canReadDestination = computed(() => can(core.adminUser, "field:withdrawals.destination_address"));
// Whether this console's key may create payouts: New payout shows once the backend says it may (or cannot say).
const createsPayouts = ref<boolean | null>(null);

const HOLD_NOTE =
  "No payout, sweep or gas top-up is sent until you release them; payouts still queue. One being signed finishes its send. For a backup or a drill.";
const RELEASE_NOTE = "Each network's lane sends its queued payouts on its next pass.";
// The hold on every send, read for the switch and the line above the list; null until read or when unreadable.
const sends = ref<PayoutSends | null>(null);
const heldLine = computed(() => {
  const held = sends.value;
  if (!held?.held) return "";
  const since = held.at ? ` since ${formatConsoleDateTime(held.at)}` : "";
  // A send already signing finishes under the hold: a backup waits for none.
  const signing = held.signing > 0 ? ` ${held.signing} already being signed will finish first.` : "";
  return `Every send is held${since}${held.by ? ` by ${held.by}` : ""}${held.reason ? `: ${held.reason}` : ""}. Nothing is sent until they are released.${signing}`;
});
async function readSends() {
  try {
    sends.value = await consoleGet<PayoutSends>("/payout-sends");
  } catch {
    sends.value = null;
  }
}

// Home's links open the list on one status (?status=needs_approval).
const asked = String(route.query.status ?? "");
const query = ref<ListQuery>({
  q: "",
  status: STATUS_TABS.some((tab) => tab.id === asked) ? asked : "all",
  network: "all",
  from: "",
  to: "",
  sort: DEFAULT_SORT,
  page: 0,
});
const search = ref("");
const records = ref<Record<string, unknown>[]>([]);
const total = ref(0);
const loaded = ref(false);
const loading = ref(false);
const error = ref("");
const opened = ref<string | null>(null);
const filtersOpen = ref(false);
const networks = ref<{ id: string; label: string; chain: string }[]>([]);
const now = ref(Date.now());

const rows = computed(() =>
  records.value.map((record) => payoutRow(record, { canReadDestination: canReadDestination.value, now: now.value })),
);
const heads = computed(() => sortHeads(query.value.sort, canReadDestination.value));
const page = computed(() => pageOf(query.value.page, total.value));
const on = computed(() => filtersOn(query.value));
const filtered = computed(() => on.value > 0 || query.value.status !== "all" || query.value.q.trim() !== "");

const dayOf = (event: Event) => (event.target as HTMLInputElement).value;

// A new filter, sort or search starts at the first page with every row closed.
function pick(patch: Partial<ListQuery>) {
  query.value = { ...query.value, page: 0, ...patch };
  opened.value = null;
}
function sortBy(field: SortField) {
  const same = query.value.sort.field === field;
  pick({ sort: { field, up: same ? !query.value.sort.up : false } });
}
function go(step: number) {
  query.value = { ...query.value, page: page.value.page + step };
  opened.value = null;
}
function reset() {
  search.value = "";
  pick({ q: "", status: "all", network: "all", from: "", to: "" });
}

let typing: ReturnType<typeof setTimeout> | undefined;
watch(search, (text) => {
  clearTimeout(typing);
  typing = setTimeout(() => pick({ q: text }), 300);
});

let again = false;
// One page under the filters; a change while a read is out reads once more after it.
async function load() {
  if (loading.value) {
    again = true;
    return;
  }
  loading.value = true;
  const asked = query.value;
  try {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        resourceId: "withdrawals",
        source: "list",
        limit: PAGE_SIZE,
        offset: Math.max(0, asked.page) * PAGE_SIZE,
        filters: payoutFilters(query.value, canReadDestination.value),
        sort: payoutSort(query.value.sort, canReadDestination.value),
      },
    });
    if (!answer || answer.error || !Array.isArray(answer.data))
      throw new Error(answer?.error || "Payouts are unavailable.");
    now.value = Date.now();
    records.value = answer.data;
    total.value = typeof answer.total === "number" ? answer.total : answer.data.length;
    error.value = "";
    loaded.value = true;
    // The list shrank under this page (a live refresh): show its last page instead.
    const bounded = pageOf(asked.page, total.value).page;
    if (bounded !== asked.page && query.value === asked) query.value = { ...asked, page: bounded };
  } catch (failure) {
    // A failed re-read keeps the rows on screen and says so.
    error.value = failure instanceof Error ? failure.message : "Payouts are unavailable.";
  } finally {
    loading.value = false;
  }
  if (again) {
    again = false;
    await load();
  }
}

watch(query, () => void load());

onMounted(async () => {
  void load();
  void readSends();
  if (mayCreate.value) {
    consoleReply("GET", "/withdrawals/access").then(
      (reply) => (createsPayouts.value = keyCreatesPayouts(reply.ok, reply.body)),
      () => (createsPayouts.value = true),
    );
  }
  if (!can(core.adminUser, "custom:reference.read")) return;
  try {
    networks.value = (await consoleCatalog(core.adminUser)).networks
      .map((network) => ({ id: network.id, label: networkTitle(network.name, network.network), chain: network.name }))
      .sort((a, b) => a.label.localeCompare(b.label));
  } catch {
    // Without the catalog the Network filter is left out; status, days and search still work.
  }
});
onBeforeUnmount(() => clearTimeout(typing));
</script>
