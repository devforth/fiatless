<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates :topics="['customers', 'transactions', 'balances', 'cases']" @change="load" />
    <PageHeader
      :title="record ? String(record.external_id ?? '') || 'Customer' : 'Customer'"
      :kind="record?.external_id ? 'Customer' : ''"
    />
    <div class="console-stack">
      <p v-if="!mayRead" role="alert" class="s-card s-muted ledger-ask">Your role cannot read this customer.</p>
      <p v-else-if="missing" role="alert" class="s-card ledger-ask font-semibold">
        <StatusMark tone="bad" icon="failed" quiet="" /><span
          ><span class="sr-only">Error: </span>Customer not found</span
        >
      </p>
      <div v-else-if="error && !record" role="alert" class="s-card ledger-ask ledger-failed">
        <p>
          <StatusMark tone="bad" icon="failed" quiet="" /><span><span class="sr-only">Error: </span>{{ error }}</span>
        </p>
        <button type="button" class="s-btn" @click="load">Try again</button>
      </div>
      <p v-else-if="!record" role="status" class="s-card s-muted ledger-ask">Loading…</p>
      <template v-else>
        <section aria-labelledby="customer-network" class="s-tile ledger-card">
          <div class="ledger-card-top">
            <h2 id="customer-network" class="ledger-card-net">
              <ChainDot :chain="chain" />
              <span><span class="sr-only">Deposit address on </span>{{ network }}</span>
            </h2>
            <p class="ledger-card-state" :class="`s-${mark.tone}`">
              <StatusMark :tone="mark.tone" :icon="mark.icon" quiet="" />
              <span><span class="sr-only">Status: </span>{{ mark.label }}</span>
            </p>
          </div>
          <div class="ledger-card-line">
            <p class="ledger-card-address" :class="{ 's-muted': !address }">
              <span class="sr-only">Address: </span>{{ address || (addressKey ? "No address yet" : "Withheld") }}
            </p>
            <CopyValue v-if="address" :value="address" what="address" />
          </div>
          <p v-if="holdings" class="s-muted m-0">
            Accepts: {{ acceptsText(holdings.all_assets, holdings.accepts, network) }}
          </p>
        </section>

        <section v-if="holdings" aria-labelledby="customer-assets" class="s-list">
          <div class="s-list-head ledger-list-head">
            <h2 id="customer-assets" class="s-list-title">Assets</h2>
          </div>
          <div role="table" aria-labelledby="customer-assets" class="ledger-table ledger-mine">
            <div role="rowgroup">
              <div role="row" class="ledger-grid ledger-head ledger-head-tight">
                <span role="columnheader">Asset</span>
                <span role="columnheader" class="s-end">Pending</span>
                <span role="columnheader" class="s-end">Balance</span>
                <span aria-hidden="true"></span>
              </div>
            </div>
            <div role="rowgroup">
              <div
                v-for="asset in holdings.assets"
                :key="asset.chain_asset_id"
                role="row"
                class="ledger-grid ledger-row"
              >
                <span role="cell" class="ledger-a font-semibold">{{ asset.symbol }}</span>
                <span role="cell" class="ledger-b ledger-amount-cell customer-pending s-muted"
                  ><span class="customer-label">Pending </span>{{ asset.pending }}</span
                >
                <span role="cell" class="ledger-c ledger-amount-cell"
                  ><span class="customer-label">Balance </span>{{ asset.balance }}</span
                >
                <span aria-hidden="true"></span>
              </div>
            </div>
          </div>
          <p v-if="!holdings.assets.length" role="status" class="ledger-empty">No assets</p>
          <ul v-if="holdings.arrivals.length" role="list" class="ledger-empty m-0 list-none text-left">
            <li v-for="arrival in holdings.arrivals" :key="arrival.chain_asset_id">
              <RouterLink to="/cases?tab=arrivals" class="s-link">{{ arrival.amount }} {{ arrival.symbol }}</RouterLink
              >, not accepted, waits for review
            </li>
          </ul>
        </section>
        <p v-if="holdingsError" role="alert" class="s-bad m-0">{{ holdingsError }}</p>

        <section v-if="holdings?.series" aria-labelledby="customer-days" class="flex flex-col gap-4">
          <h2 id="customer-days" class="sr-only">Payments per day</h2>
          <div class="flex flex-wrap items-center gap-2">
            <div role="group" aria-label="Range" class="s-seg-track">
              <button
                v-for="days in RANGES"
                :key="days"
                type="button"
                class="s-seg"
                :aria-pressed="range === days ? 'true' : 'false'"
                @click="pickRange(days)"
              >
                {{ days }} days
              </button>
            </div>
            <div v-if="holdings.series.received.length > 1" role="group" aria-label="Asset" class="s-seg-track">
              <button
                v-for="asset in holdings.series.received"
                :key="asset.chain_asset_id"
                type="button"
                class="s-seg"
                :aria-pressed="receivedAsset?.chain_asset_id === asset.chain_asset_id ? 'true' : 'false'"
                @click="token = asset.chain_asset_id"
              >
                {{ asset.symbol }}
              </button>
            </div>
          </div>
          <FlowBars
            v-if="received"
            title-id="customer-received"
            title="Received"
            :chart="received.chart"
            :headline="received.total"
            :headline-note="countText(received.count, 'payment')"
            :axis-text="(value: number) => String(Number(value.toPrecision(3)))"
            :days="received.days"
            :helper="`UTC ${received.weeks ? 'weeks' : 'days'} · confirmed only`"
            :marks="received.marks"
            :marks-label="marksLabel"
            @plot-width="plot = $event"
          />
          <p v-else role="status" class="s-muted m-0">
            No {{ receivedAsset?.symbol ?? "" }} payments in the last {{ range }} days
          </p>
        </section>

        <section v-if="mayPayments" aria-labelledby="customer-payments" class="s-list">
          <div class="s-list-head ledger-list-head">
            <h2 id="customer-payments" class="s-list-title">Payments</h2>
            <RouterLink :to="viewAll" class="s-link">
              View all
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
          <div class="ledger-scroll">
            <div role="table" aria-labelledby="customer-payments" class="ledger-table ledger-mine">
              <div role="rowgroup">
                <div role="row" class="ledger-grid ledger-head ledger-head-tight">
                  <span role="columnheader">Time</span>
                  <span role="columnheader">Status</span>
                  <span role="columnheader" class="s-end">Amount</span>
                  <span aria-hidden="true"></span>
                </div>
              </div>
              <div role="rowgroup">
                <div v-for="row in payments" :key="row.id" role="row" class="ledger-grid ledger-row">
                  <span role="cell" class="ledger-a">
                    <button
                      type="button"
                      class="ledger-go ledger-time"
                      aria-haspopup="dialog"
                      :title="row.at"
                      @click="open(row.id)"
                    >
                      <span class="sr-only">Payment, </span>{{ row.ago }}
                    </button>
                  </span>
                  <span role="cell" class="ledger-b"
                    ><StatusMark :tone="row.tone" :icon="row.icon" :word="row.status"
                  /></span>
                  <span role="cell" class="ledger-c ledger-amount-cell">{{ row.amount }}</span>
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
          <p v-if="paymentsError" role="alert" class="ledger-empty s-bad">{{ paymentsError }}</p>
          <p v-else-if="paymentsLoaded && !payments.length" role="status" class="ledger-empty">No payments yet</p>
        </section>

        <section class="s-card">
          <h2 class="m-0 text-sm">
            <button
              type="button"
              class="s-row ledger-more ledger-more-card"
              :aria-expanded="info ? 'true' : 'false'"
              aria-controls="customer-details"
              @click="info = !info"
            >
              <span>Details</span>
              <svg
                width="16"
                height="16"
                viewBox="0 0 24 24"
                fill="none"
                stroke="#9AA7B4"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
                class="flex-none"
              >
                <path :d="info ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
              </svg>
            </button>
          </h2>
          <div v-if="info" id="customer-details" class="ledger-dgrid-wrap">
            <dl class="ledger-dgrid">
              <div v-for="[label, value] in details" :key="label">
                <dt>{{ label }}</dt>
                <dd>
                  <template v-if="label === 'ID'"
                    ><span :title="value" class="font-semibold s-num">{{ shortAddress(value) }}</span
                    ><CopyValue :value="value" what="ID" icon
                  /></template>
                  <template v-else-if="label === 'History failure' && failureHelp"
                    ><span class="font-semibold">{{ value }}</span>
                    <a :href="failureHelp" target="_blank" rel="noopener noreferrer" class="s-link"
                      >What to do</a
                    ></template
                  >
                  <span v-else class="font-semibold">{{ value }}</span>
                </dd>
              </div>
            </dl>
          </div>
        </section>
      </template>
    </div>
    <PaymentDrawer :record="selected" :customer-row="false" @close="selected = null" />
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import ChainDot from "../components/ChainDot.vue";
import CopyValue from "../components/CopyValue.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import PaymentDrawer from "../components/PaymentDrawer.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { foreignKeyOf, shortAddress } from "../shared/addressDisplay";
import { networkTitle } from "../shared/chainHue";
import { paymentRow } from "../lib/ledgerQuery";
import { setPageTitle } from "../lib/pageTitle";
import { runtimeDocsUrl } from "../shared/runbooks";
import { CUSTOMER_STATUS, acceptsText, customerDetails, customerStatus, failureLink } from "../shared/walletListState";
import FlowBars from "../components/FlowBars.vue";
import { flowChart, sumPoints } from "../lib/flowBars";
import { addExactDecimals } from "../shared/exactDecimal";
import { countText, daySpans, listHref, markGroups, seriesColumns, spanText } from "../lib/chartMarks";
import { consoleGet } from "../shared/api";

// Days in UTC; a confirmed payment counts on the day of its block, as Payments filters it (src/api/customerAssets.ts).
const RANGES = [7, 30, 90] as const;
type Holdings = {
  all_assets: boolean;
  accepts: string[];
  assets: { chain_asset_id: string; symbol: string; pending: string; balance: string }[];
  arrivals: { chain_asset_id: string; symbol: string; amount: string }[];
  series: {
    days: string[];
    received: { chain_asset_id: string; symbol: string; amounts: string[]; payments: number[] }[];
  } | null;
};

// The customer's newest payments; View all opens the rest on Payments.
const SHOWN = 5;
type Row = Record<string, unknown>;
const route = useRoute();
const core = useCoreStore();
const id = computed(() => String(route.params.id ?? route.params.primaryKey ?? ""));
const mayRead = computed(() => can(core.adminUser, "deposit_wallets:show"));
const mayPayments = computed(() => can(core.adminUser, "payments:list"));
const addressKey = computed(() => can(core.adminUser, "field:deposit_wallets.address"));
onMounted(() => setPageTitle("Customer"));

const record = ref<Row | null>(null);
const missing = ref(false);
const loading = ref(false);
const error = ref("");
const info = ref(false);
const records = ref<Row[]>([]);
const paymentsLoaded = ref(false);
const paymentsError = ref("");
const selected = ref<Row | null>(null);
const now = ref(Date.now());

const text = (value: unknown) => (typeof value === "string" ? value : "");
const chain = computed(() => text(record.value?._chain_name));
const network = computed(() => networkTitle(record.value?._chain_name, record.value?._chain_network));
// The address is absent from the record without its key.
const address = computed(() => text(record.value?.address));
const mark = computed(
  () => CUSTOMER_STATUS[customerStatus({ history_sync_status: text(record.value?.history_sync_status) || null })],
);
const details = computed(() => customerDetails(record.value ?? {}));
const failureHelp = computed(() =>
  failureLink(
    {
      history_sync_status: text(record.value?.history_sync_status) || null,
      history_sync_failure_code: text(record.value?.history_sync_failure_code) || null,
    },
    runtimeDocsUrl(core.config),
  ),
);
const payments = computed(() => records.value.map((row) => paymentRow(row, now.value)));
const holdings = ref<Holdings | null>(null);
const holdingsError = ref("");
const range = ref<(typeof RANGES)[number]>(30);
const token = ref("");
const receivedAsset = computed(
  () =>
    holdings.value?.series?.received.find((asset) => asset.chain_asset_id === token.value) ??
    holdings.value?.series?.received[0] ??
    null,
);
// One bar a day, or a week past 30 days; the bars, their headline and each mark count the same confirmed payments, the
// mark opening them on Payments. A mark takes several bars where one would be under 44 px.
const plot = ref(0);
const marksLabel = computed(() => {
  const span = range.value > 30 || received.value?.grouped ? "week" : "day";
  return `${receivedAsset.value?.symbol ?? ""} received per ${span}, past ${range.value} days. Left and right arrows move between ${span}s, Enter opens the ${span}.`;
});
const received = computed(() => {
  const series = holdings.value?.series;
  const asset = receivedAsset.value;
  if (!series || !asset || !record.value || !asset.payments.some((count) => count > 0)) return null;
  const today = new Date().toISOString().slice(0, 10);
  const spans = daySpans(series.days, range.value > 30 ? 7 : 1);
  const points = spans.map((span) => ({
    in: asset.amounts.slice(span.from, span.to + 1).reduce((sum, amount) => addExactDecimals(sum, amount), "0"),
    out: "0",
    payments: asset.payments.slice(span.from, span.to + 1).reduce((sum, count) => sum + count, 0),
    payouts: 0,
    inUnpriced: 0,
    outUnpriced: 0,
  }));
  const ends = spans.map((span) => series.days[span.to]);
  const groups = markGroups(spans.length, plot.value, range.value > 30 ? 1 : 7);
  const grouped = groups.map((group) => sumPoints(points.slice(group.from, group.to + 1)));
  const unit = (exact: string) => `${exact} ${asset.symbol}`;
  const scope = {
    deposit_wallet_id: id.value,
    customer: text(record.value.external_id),
    chain_asset_id: asset.chain_asset_id,
  };
  const network = foreignKeyOf(record.value, "blockchain_id") ?? "all";
  return {
    weeks: range.value > 30,
    days: ends,
    chart: flowChart(points, ends, unit, today),
    total: unit(points.reduce((sum, point) => addExactDecimals(sum, point.in), "0")),
    count: points.reduce((sum, point) => sum + point.payments, 0),
    grouped: groups.length < spans.length,
    marks: seriesColumns({
      spans: groups.map((group) => {
        const [from, to] = [series.days[spans[group.from].from], series.days[spans[group.to].to]];
        return { from, to, date: spanText(from, to, today), bars: group.to - group.from + 1 };
      }),
      shown: grouped.map((point) => unit(point.in)),
      counts: grouped.map((point) => point.payments),
      noun: "payment",
      href: (from, to) => listHref("payments", { from, to }, { network, status: "confirmed", scope }),
    }),
  };
});

function pickRange(days: (typeof RANGES)[number]) {
  range.value = days;
  void loadHoldings();
}

// The address's assets now and its days, from the console's own read; a failed re-read keeps the last.
async function loadHoldings() {
  try {
    holdings.value = await consoleGet(`/deposit-wallets/${encodeURIComponent(id.value)}/assets?days=${range.value}`);
    holdingsError.value = "";
  } catch {
    if (!holdings.value) holdingsError.value = "Assets could not be read";
  }
}
const viewAll = computed(() => {
  const query = new URLSearchParams({
    customer: text(record.value?.external_id),
    deposit_wallet: text(record.value?.id),
  });
  const blockchain = foreignKeyOf(record.value, "blockchain_id");
  if (blockchain) query.set("network", blockchain);
  return `/resource/payments?${query}`;
});

function open(paymentId: string) {
  selected.value = records.value.find((row) => row.id === paymentId) ?? null;
}

const read = (resourceId: string, source: "show" | "list", filters: unknown[], limit: number, sort: unknown[] = []) =>
  callAdminForthApi({
    path: "/get_resource_data",
    method: "POST",
    body: { resourceId, source, filters, sort, limit, offset: 0 },
  });

let again = false;
// The record and its payments through the resources' own reads, so their gates and hooks apply; a failed re-read keeps the last.
async function load() {
  if (!mayRead.value) return;
  if (loading.value) {
    again = true;
    return;
  }
  loading.value = true;
  try {
    const answer = await read("deposit_wallets", "show", [{ field: "id", operator: "eq", value: id.value }], 1);
    if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error);
    missing.value = !answer.data[0];
    if (answer.data[0]) record.value = answer.data[0];
    error.value = "";
  } catch {
    error.value = "Customer could not be read";
  }
  if (record.value && mayPayments.value) {
    try {
      const answer = await read(
        "payments",
        "list",
        [{ field: "deposit_wallet_id", operator: "eq", value: id.value }],
        SHOWN,
        [
          { field: "event_time", direction: "desc" },
          { field: "id", direction: "desc" },
        ],
      );
      if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error);
      records.value = answer.data;
      now.value = Date.now();
      paymentsError.value = "";
      paymentsLoaded.value = true;
      const shown = selected.value && answer.data.find((row: Row) => row.id === selected.value?.id);
      if (shown) selected.value = shown;
    } catch {
      if (!paymentsLoaded.value) paymentsError.value = "Payments could not be read";
    }
  }
  if (record.value) await loadHoldings();
  loading.value = false;
  if (again) {
    again = false;
    await load();
  }
}

onMounted(load);
</script>

<style scoped>
/* The column heads name the amounts; on a phone, where the heads hide, each amount names itself. */
.customer-label {
  position: absolute;
  width: 1px;
  height: 1px;
  overflow: hidden;
  clip-path: inset(50%);
  white-space: nowrap;
}
@media (max-width: 819px) {
  .customer-label {
    position: static;
    width: auto;
    height: auto;
    overflow: visible;
    clip-path: none;
    font-weight: 400;
  }
  html.dark .customer-pending {
    text-align: left;
  }
}
</style>
