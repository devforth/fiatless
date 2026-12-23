<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates :topics="['transactions']" @change="load" />
    <PageHeader title="Payments" />
    <div class="console-stack">
      <p v-if="!mayRead" role="alert" class="s-card s-muted ledger-ask ledger-ask-list">
        Your role cannot read payments.
      </p>
      <p v-else-if="!loaded && !error" role="status" class="s-card s-muted ledger-ask ledger-ask-list">Loading…</p>
      <div v-else-if="!loaded" role="alert" class="s-card ledger-ask ledger-ask-list ledger-failed">
        <p>
          <StatusMark tone="bad" icon="failed" quiet="" /><span><span class="sr-only">Error: </span>{{ error }}</span>
        </p>
        <button type="button" class="s-btn" @click="load">Try again</button>
      </div>
      <section v-else aria-label="Payments" class="s-card">
        <LedgerFilters
          v-model="query"
          kind="payments"
          search-label="Customer"
          search-icon
          :networks="networks"
          :assets="assets"
          :asset-names="assetNames"
          :customer-names="customerNames"
        />
        <div class="ledger-scroll">
          <div role="table" aria-label="Payments" class="ledger-table ledger-pay">
            <LedgerHead :heads="LEDGER_HEADS.payments" :sort="query.sort" @sort="sortBy" />
            <div role="rowgroup">
              <div v-for="row in rows" :key="row.id" role="row" class="ledger-grid ledger-row">
                <span role="cell" class="ledger-when s-muted" :title="row.at">{{ row.ago }}</span>
                <span role="cell" class="ledger-a">
                  <button type="button" class="ledger-go" aria-haspopup="dialog" @click="open(row.id)">
                    <span class="sr-only">Payment from </span><span class="truncate">{{ row.customer }}</span>
                  </button>
                </span>
                <span role="cell" class="ledger-b ledger-net"
                  ><ChainDot :chain="row.chain" small /><span class="truncate">{{ row.network }}</span></span
                >
                <span role="cell" class="ledger-d"
                  ><StatusMark :tone="row.tone" :icon="row.icon" :word="row.status"
                /></span>
                <span role="cell" class="ledger-c ledger-amount-cell"
                  >{{ row.amount
                  }}<span class="s-usd"><span class="sr-only">In dollars: </span>{{ row.usd }}</span></span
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
                  class="ledger-chev"
                >
                  <path d="M9.5 6l6 6-6 6" />
                </svg>
              </div>
            </div>
          </div>
        </div>
        <p v-if="error" role="alert" class="ledger-empty s-bad">{{ error }}</p>
        <p v-else-if="total === 0" role="status" class="ledger-empty">No payments found</p>
        <LedgerPager v-if="total > 0" :range="page.range" :first="page.first" :last="page.last" @go="go" />
      </section>
    </div>
    <PaymentDrawer :record="selected" @close="selected = null" />
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import ChainDot from "../components/ChainDot.vue";
import LedgerFilters from "../components/LedgerFilters.vue";
import LedgerHead from "../components/LedgerHead.vue";
import LedgerPager from "../components/LedgerPager.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import PaymentDrawer from "../components/PaymentDrawer.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { resolveDeploymentMode, runtimeModeMeta } from "../shared/deploymentMode";
import {
  LEDGER_HEADS,
  assetOptions,
  ledgerFilters,
  ledgerSort,
  linkedQuery,
  listUrl,
  networkOptions,
  paymentRow,
  type LedgerQuery,
} from "../lib/ledgerQuery";
import { PAGE_SIZE, pageOf } from "../lib/payoutList";
import { consoleCatalog } from "../lib/catalogData";

type Row = Record<string, unknown>;
const route = useRoute();
const core = useCoreStore();
// The resource gates and backendOnly enforce these; here they only decide what is drawn and asked for.
const mayRead = computed(() => can(core.adminUser, "payments:list"));

const mode = resolveDeploymentMode(runtimeModeMeta(core.config));
// The filters live in the URL, as a chart's mark, a customer's View all or a shared link sets them.
const query = ref<LedgerQuery>(linkedQuery("payments", route.query, mode));
const router = useRouter();
const urlOf = (asked: LedgerQuery) => JSON.stringify(listUrl(asked));
watch(query, (asked) => {
  if (urlOf(asked) !== urlOf(linkedQuery("payments", route.query, mode)))
    void router.replace({ query: listUrl(asked) });
});
watch(
  () => route.query,
  (raw) => {
    const read = linkedQuery("payments", raw, mode);
    if (urlOf(read) !== urlOf(query.value)) query.value = { ...read, sort: query.value.sort };
  },
);
const assetNames = ref<Record<string, string>>({});
const customerNames = ref<Record<string, string>>({});
const records = ref<Row[]>([]);
const total = ref(0);
const loaded = ref(false);
const loading = ref(false);
const error = ref("");
const now = ref(Date.now());
const selected = ref<Row | null>(null);
const networks = ref<{ id: string; label: string; chain: string }[]>([]);
const assets = ref<string[]>([]);

const rows = computed(() => records.value.map((record) => paymentRow(record, now.value)));
const page = computed(() => pageOf(query.value.page, total.value));

function sortBy(field: string) {
  const same = query.value.sort.field === field;
  query.value = { ...query.value, page: 0, sort: { field, up: same ? !query.value.sort.up : field !== "event_time" } };
}
function go(step: number) {
  query.value = { ...query.value, page: page.value.page + step };
}
function open(id: string) {
  selected.value = records.value.find((record) => record.id === id) ?? null;
}

let again = false;
// One page under the filters; a change while a read is out reads once more after it.
async function load() {
  if (!mayRead.value) return;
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
        resourceId: "payments",
        source: "list",
        limit: PAGE_SIZE,
        offset: Math.max(0, asked.page) * PAGE_SIZE,
        filters: ledgerFilters("payments", asked, { sender: false, recipient: false }, Date.now()),
        sort: ledgerSort(asked.sort),
      },
    });
    if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error);
    now.value = Date.now();
    records.value = answer.data;
    // One deposit address is one customer's, whom its payments name.
    const address = asked.scope.deposit_wallet_id;
    if (address && answer.data.length > 0) customerNames.value[address] = String(answer.data[0].customer ?? "");
    total.value = typeof answer.total === "number" ? answer.total : answer.data.length;
    error.value = "";
    loaded.value = true;
    // An open payment follows its row as it confirms.
    const open = selected.value && answer.data.find((record: Row) => record.id === selected.value?.id);
    if (open) selected.value = open;
    // The list shrank under this page (a live refresh): show its last page instead.
    const bounded = pageOf(asked.page, total.value).page;
    if (bounded !== asked.page && query.value === asked) query.value = { ...asked, page: bounded };
  } catch (failure) {
    // A failed re-read keeps the rows on screen and says so.
    const why = failure instanceof Error ? failure.message : "";
    error.value = `Payments could not be read${why && `. ${why}`}`;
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
  if (!mayRead.value) return;
  // Without these the filter is left out; the rest still works.
  callAdminForthApi({
    path: "/get_resource_foreign_data",
    method: "POST",
    body: { resourceId: "payments", column: "blockchain_id", limit: 100, offset: 0 },
  }).then(
    (answer) => {
      networks.value = networkOptions(answer?.items, mode === "mainnet");
    },
    () => {},
  );
  if (can(core.adminUser, "custom:reference.read"))
    consoleCatalog(core.adminUser).then(
      (found) => {
        assets.value = assetOptions(found.assets);
        assetNames.value = Object.fromEntries(found.assets.map((asset) => [asset.id, String(asset.symbol ?? "")]));
      },
      () => {},
    );
});
</script>
