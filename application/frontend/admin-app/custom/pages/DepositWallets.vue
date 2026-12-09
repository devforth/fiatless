<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates :topics="['customers']" @change="live" />
    <PageHeader title="Customers" />
    <div class="console-stack">
      <p v-if="!mayRead" role="alert" class="s-card s-muted ledger-ask ledger-ask-list">
        Your role cannot read customers.
      </p>
      <p v-else-if="!loaded && !error" role="status" class="s-card s-muted ledger-ask ledger-ask-list">Loading…</p>
      <div v-else-if="!loaded" role="alert" class="s-card ledger-ask ledger-ask-list ledger-failed">
        <p>
          <StatusMark tone="bad" icon="failed" quiet="" /><span><span class="sr-only">Error: </span>{{ error }}</span>
        </p>
        <button type="button" class="s-btn" @click="load()">Try again</button>
      </div>
      <section v-else aria-label="Customers" class="s-card">
        <div role="group" aria-label="Filters" class="ledger-bar">
          <span class="ledger-search ledger-search-icon ledger-search-wide">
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
              <path d="M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM20 20l-4-4" />
            </svg>
            <label for="customers-q" class="sr-only">{{ searchLabel }}</label>
            <input
              id="customers-q"
              v-model="search"
              type="search"
              class="s-field"
              :placeholder="searchLabel"
              autocomplete="off"
              spellcheck="false"
            />
          </span>
          <Segmented
            label="Status"
            :options="STATUSES"
            :model-value="status"
            @update:model-value="(value) => pick({ status: value })"
          />
          <template v-if="chains.length">
            <label for="customers-net" class="sr-only">Network</label>
            <select id="customers-net" class="ledger-pick" :value="chain" @change="pickChain">
              <option value="">All networks</option>
              <option v-for="item in chains" :key="item.id" :value="item.id">
                {{ networkTitle(item.name, item.network) }}
              </option>
            </select>
          </template>
          <button v-if="search || status !== 'all' || chain" type="button" class="s-link ledger-clear" @click="clear">
            Clear
          </button>
          <button
            type="button"
            class="s-icon-btn ledger-refresh"
            aria-label="Refresh"
            :disabled="loading"
            @click="refresh"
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
              <path d="M20 11a8 8 0 1 0-2.3 5.7M20 4v7h-7" />
            </svg>
          </button>
        </div>
        <div class="ledger-scroll">
          <div
            role="table"
            aria-label="Customers"
            class="ledger-table"
            :class="addressVisible ? 'ledger-cust-addr' : 'ledger-cust'"
          >
            <LedgerHead :heads="heads" :sort="sortState" @sort="sortBy" />
            <div role="rowgroup">
              <div v-for="row in shown" :key="row.id" role="row" class="ledger-grid ledger-row">
                <span role="cell" class="ledger-a">
                  <RouterLink
                    v-if="mayShow"
                    :to="`/resource/deposit_wallets/show/${encodeURIComponent(row.id)}`"
                    class="ledger-go"
                    ><span class="sr-only">Customer </span
                    ><span class="truncate">{{ row.external_id }}</span></RouterLink
                  >
                  <span v-else class="truncate font-medium">{{ row.external_id }}</span>
                </span>
                <span role="cell" class="ledger-b ledger-net"
                  ><ChainDot :chain="row.chain_name" small /><span class="truncate">{{
                    networkTitle(row.chain_name, row.network)
                  }}</span></span
                >
                <span role="cell" class="ledger-accepts truncate">{{
                  acceptsText(row.accepts_all_assets, row.accepts)
                }}</span>
                <span v-if="addressVisible" role="cell" class="ledger-d ledger-party">
                  <template v-if="row.address">
                    <span :title="row.address" class="truncate s-num">{{ shortAddress(row.address) }}</span>
                    <CopyValue
                      :value="row.address"
                      :what="`${row.external_id} address, ${networkTitle(row.chain_name, row.network)}`"
                      icon
                      class="ledger-lift"
                    />
                  </template>
                  <span v-else class="s-muted"
                    ><span aria-hidden="true">—</span><span class="sr-only">No address yet</span></span
                  >
                </span>
                <span
                  role="cell"
                  class="ledger-c"
                  :title="row.reason || undefined"
                  :class="{ 'ledger-lift': row.reason }"
                >
                  <StatusMark
                    :tone="row.mark.tone"
                    :icon="row.mark.icon"
                    :word="row.state === 'ready' ? '' : row.mark.label"
                    quiet="Ready"
                  />
                  <span v-if="row.reason" class="sr-only">: {{ row.reason }}</span>
                </span>
                <span role="cell" class="ledger-when s-end s-muted s-num" :title="formatConsoleUtc(row.created_at)">{{
                  agoText(row.created_at, now)
                }}</span>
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
                  class="ledger-chev"
                >
                  <path d="M9.5 6l6 6-6 6" />
                </svg>
              </div>
            </div>
          </div>
        </div>
        <p v-if="error" role="alert" class="ledger-empty s-bad">{{ error }}</p>
        <p v-else-if="total === 0" role="status" class="ledger-empty">No customers found</p>
        <LedgerPager v-if="total > 0" :range="pager.range" :first="pager.first" :last="pager.last" @go="go" />
        <p class="sr-only" role="status">{{ said }}</p>
      </section>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import ChainDot from "../components/ChainDot.vue";
import CopyValue from "../components/CopyValue.vue";
import LedgerHead from "../components/LedgerHead.vue";
import LedgerPager from "../components/LedgerPager.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import Segmented from "../components/Segmented.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { shortAddress } from "../shared/addressDisplay";
import { networkTitle } from "../shared/chainHue";
import { formatConsoleUtc } from "../shared/consoleDate";
import { consoleGet } from "../shared/api";
import { agoText } from "../shared/homeBalances";
import { PAGE_SIZE, pageOf } from "../lib/payoutList";
import {
  CUSTOMER_STATUS,
  acceptsText,
  customerStatus,
  failureReason,
  type CustomerStatus,
} from "../shared/walletListState";

type Row = {
  id: string;
  external_id: string;
  blockchain_id: string;
  chain_name: string;
  network: string;
  address: string | null;
  history_sync_status: string | null;
  history_sync_failure_code?: string | null;
  history_sync_failure_message?: string | null;
  created_at: string;
  accepts_all_assets: boolean;
  accepts: string[];
};
const core = useCoreStore();
// The list route and its address key decide what is read; here they only decide what is drawn.
const mayRead = computed(() => can(core.adminUser, "deposit_wallets:list"));
const mayShow = computed(() => can(core.adminUser, "deposit_wallets:show"));
const searchLabel = computed(() =>
  can(core.adminUser, "field:deposit_wallets.address") ? "Customer or address" : "Customer",
);

const STATUSES = [
  { id: "all", label: "All" },
  ...Object.entries(CUSTOMER_STATUS).map(([id, mark]) => ({ id, label: mark.label })),
];
const SORTS: Record<string, string> = { customer: "customer", blockchain_id: "chain", created_at: "created" };

const search = ref("");
const status = ref("all");
const chain = ref("");
const sort = ref({ field: "created_at", up: false });
const page = ref(0);
const rows = ref<Row[]>([]);
const chains = ref<{ id: string; name: string; network: string }[]>([]);
const total = ref(0);
const addressVisible = ref(false);
const loading = ref(false);
const loaded = ref(false);
const error = ref("");
const said = ref("");
const now = ref(Date.now());

const sortState = computed(() => sort.value);
const heads = computed(() => [
  { label: "Customer", field: "customer" },
  { label: "Network", field: "blockchain_id" },
  { label: "Accepts", field: null },
  ...(addressVisible.value ? [{ label: "Address", field: null }] : []),
  { label: "Status", field: null },
  { label: "Created", field: "created_at", end: true },
]);
const shown = computed(() =>
  rows.value.map((row) => {
    const state: CustomerStatus = customerStatus(row);
    return { ...row, state, mark: CUSTOMER_STATUS[state], reason: state === "failed" ? failureReason(row) : "" };
  }),
);
const pager = computed(() => pageOf(page.value, total.value));

function pick(patch: { status?: string; chain?: string }) {
  if (patch.status !== undefined) status.value = patch.status;
  if (patch.chain !== undefined) chain.value = patch.chain;
  page.value = 0;
  void load();
}
const pickChain = (event: Event) => pick({ chain: (event.target as HTMLSelectElement).value });
function sortBy(field: string) {
  sort.value = { field, up: sort.value.field === field ? !sort.value.up : field !== "created_at" };
  page.value = 0;
  void load();
}
function go(step: number) {
  page.value = pager.value.page + step;
  void load();
}
function clear() {
  search.value = "";
  pick({ status: "all", chain: "" });
}
function refresh() {
  void load().then(() => {
    if (!error.value) said.value = "List refreshed.";
  });
}
// A change elsewhere: once no read is in flight, re-read the same page and filters quietly; a failed read keeps the rows.
function live() {
  if (reading) {
    again = true;
    return;
  }
  void load(true);
}

let request = 0,
  reading = 0,
  again = false;
async function load(quiet = false) {
  if (!mayRead.value) return;
  const current = ++request;
  reading++;
  said.value = "";
  if (!quiet) loading.value = true;
  const query = new URLSearchParams({
    page: String(page.value + 1),
    limit: String(PAGE_SIZE),
    sort: SORTS[sort.value.field],
    direction: sort.value.up ? "asc" : "desc",
  });
  if (chain.value) query.set("chain", chain.value);
  if (search.value.trim()) query.set("search", search.value.trim());
  if (status.value !== "all") query.set("status", status.value);
  try {
    const body = await consoleGet<any>(`/deposit-wallets/list?${query}`);
    if (current !== request) return;
    rows.value = body.rows;
    chains.value = body.chains;
    total.value = Number(body.total);
    page.value = Number(body.page) - 1;
    addressVisible.value = body.address_visible === true;
    now.value = Date.now();
    loaded.value = true;
    error.value = "";
  } catch {
    if (current === request && (!quiet || !loaded.value)) error.value = "Customers could not be read";
  } finally {
    if (current === request) loading.value = false;
    if (--reading === 0 && again) {
      again = false;
      live();
    }
  }
}

// The search goes out once typing pauses.
let typing: ReturnType<typeof setTimeout> | undefined;
watch(search, () => {
  clearTimeout(typing);
  typing = setTimeout(() => {
    page.value = 0;
    void load();
  }, 300);
});
onMounted(() => void load());
onBeforeUnmount(() => {
  ++request;
  again = false;
  clearTimeout(typing);
});
</script>
