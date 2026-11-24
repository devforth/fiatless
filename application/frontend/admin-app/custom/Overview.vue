<template>
  <main class="console-page" :aria-busy="loading">
    <LiveUpdates :topics="['balances', 'payouts', 'sync']" @change="refresh" />
    <LiveUpdates :topics="['transactions', 'payouts']" @change="refreshLatest" />
    <PageHeader title="Home">
      <template v-if="canReceive" #actions>
        <a :href="`${CONSOLE_BASE_URL}/receive`" class="s-btn">
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 4v11M7 10l5 5 5-5M5 20h14" /></svg>
          Receive
        </a>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p v-if="!canBalances && !canPayouts && !canPayments" class="s-muted">Ask an administrator for access.</p>
      <template v-else>
        <section v-if="canBalances" aria-labelledby="home-custody" class="s-tiles">
          <Tile class="flex-[1_1_300px]" heading-id="home-custody" label="In custody" :figure="hero.total" :helper="heroHelper"
            :rows="[{ label: 'Ready to pay out', value: hero.ready }, { label: 'In customer addresses', value: hero.deposits }]" />
          <StepChart class="flex-[2.2_1_420px]" title-id="home-chart" title="Treasury, past month" :chart="chart" :helper="chartHelper"
            :empty="holdingsError || 'Nothing to chart yet'" />
        </section>
        <p v-if="balanceError" role="alert" class="s-bad m-0">{{ balanceError }}</p>

        <section v-if="lines.length || incidents.length || setAside.length || attentionErrors.length" aria-labelledby="home-attention">
          <h2 id="home-attention" class="sr-only">Needs attention</h2>
          <p v-for="message in attentionErrors" :key="message" role="alert" class="s-bad mb-2 mt-0">{{ message }}</p>
          <ul role="list" class="s-lines">
            <AttentionLine v-for="line in lines" :key="line.key" :what="line.what" :short="line.short" :detail="line.detail" :href="line.href" :tone="line.tone">
              <a v-if="line.topUp" :href="`${CONSOLE_BASE_URL}${line.topUp}`" class="s-btn s-btn-primary">Top up</a>
              <p v-else-if="line.ask" class="s-muted m-0">{{ ASK_TO_TOP_UP }}</p>
            </AttentionLine>
            <TreasuryIncidents :incidents="incidents" @acknowledged="refresh" />
            <SetAsideItems :items="setAside" @returned="refresh" @changed="refresh" />
          </ul>
        </section>

        <section v-if="canBalances && cards.length" aria-labelledby="home-networks" class="s-list">
          <h2 id="home-networks" class="s-list-title">Networks</h2>
          <ul role="list" class="m-0 list-none p-0">
            <DisclosureRow v-for="card in cards" :key="card.id" :panel-id="`home-net-${card.id}`" :open="openNetwork === card.id"
              :name="card.name" :chain="card.chain" :word="card.word" :tone="card.tone" :value="card.value"
              @toggle="openNetwork = openNetwork === card.id ? null : card.id">
              <ul role="list" :aria-label="`${card.name} holds`"><li v-for="hold in card.holds" :key="hold">{{ hold }}</li></ul>
              <div class="flex flex-wrap items-center gap-x-4 gap-y-1">
                <a v-if="canNetworkPage" :href="`${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(card.id)}`" class="s-link">
                  Open network page
                  <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9.5 6l6 6-6 6" /></svg>
                </a>
                <a v-if="canReceive" :href="`${CONSOLE_BASE_URL}/receive?network=${encodeURIComponent(card.id)}`" class="s-btn">
                  <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 4v11M7 10l5 5 5-5M5 20h14" /></svg>
                  Receive<span class="sr-only"> on {{ card.name }}</span>
                </a>
              </div>
              <p v-for="note in card.notes" :key="note.text" class="s-note m-0" :class="NOTE_TONES[note.tone]" :title="note.title">{{ note.text }}</p>
            </DisclosureRow>
          </ul>
        </section>

        <section v-if="tabs.length" aria-labelledby="home-latest" class="s-list">
          <div class="s-list-head">
            <h2 id="home-latest" class="s-list-title">Latest</h2>
            <Segmented v-model="tab" label="Show" :options="tabs" />
          </div>
          <div class="overflow-x-auto">
            <div role="table" aria-labelledby="home-latest" class="s-ltable">
              <div role="rowgroup">
                <div role="row" class="s-grid s-thead">
                  <span role="columnheader">Type</span>
                  <span role="columnheader">Network</span>
                  <span role="columnheader">Status</span>
                  <span role="columnheader" class="s-end">Amount</span>
                  <span role="columnheader" class="s-end">When</span>
                </div>
              </div>
              <div role="rowgroup">
                <div v-for="row in latest" :key="row.key" role="row" class="s-grid s-trow">
                  <span role="cell" class="font-medium">{{ row.type }}</span>
                  <span role="cell" class="flex min-w-0 items-center gap-2.5"><ChainDot :chain="row.chain" small /><span class="whitespace-nowrap">{{ row.network }}</span></span>
                  <span role="cell"><StatusMark :tone="row.tone" :word="row.word" :icon="row.icon" /></span>
                  <span role="cell" class="s-value">{{ row.amount }}</span>
                  <span role="cell" class="s-end s-muted s-when whitespace-nowrap">{{ row.ago }}</span>
                </div>
              </div>
            </div>
            <p v-if="!latest.length" role="status" class="s-muted m-0 px-4 py-4">{{ latestError || (loaded ? 'Nothing yet' : 'Loading…') }}</p>
          </div>
        </section>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import PageHeader from "./PageHeader.vue";
import LiveUpdates from "./LiveUpdates.vue";
import Tile from "./Tile.vue";
import StepChart from "./StepChart.vue";
import AttentionLine from "./AttentionLine.vue";
import DisclosureRow from "./DisclosureRow.vue";
import Segmented from "./Segmented.vue";
import StatusMark from "./StatusMark.vue";
import ChainDot from "./ChainDot.vue";
import TreasuryIncidents from "./TreasuryIncidents.vue";
import SetAsideItems from "./SetAsideItems.vue";
import { can } from "./can";
import { consoleCatalog } from "./catalogData";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { resolveDeploymentMode, runtimeModeMeta } from "./deploymentMode";
import {
  assetSymbol, attentionLines, homeBalanceRows, homeHero, latestRows, networkCards, treasurySeries,
  type AssetInfo, type AttentionPayout, type Checkpoint, type HomeRow, type LatestItem, type LatestKind, type TreasuryRow,
} from "./homeBalances";
import { stepChart } from "./stepChart";
import { ASK_TO_TOP_UP, RECEIVE_KEY, type Shortfall } from "./treasuryReceive";
import type { Incident } from "./treasuryIncidents";
import type { TreasuryNetwork } from "./treasuryCount";
import type { Rate } from "./rates";

// Not toneClass: a note is text on a card, so its colour is the tone's word colour.
const NOTE_TONES: Record<string, string> = { positive: "s-good", warning: "s-warn", negative: "s-bad", neutral: "s-muted" };

const core = useCoreStore();
const canBalances = computed(() => can(core.adminUser, "custom:balances.read"));
const canPayouts = computed(() => can(core.adminUser, "withdrawals:list"));
const canPayments = computed(() => can(core.adminUser, "payments:list"));
const canReceive = computed(() => can(core.adminUser, RECEIVE_KEY));
const canNetworkPage = computed(() => can(core.adminUser, "blockchains:show"));
const testnet = computed(() => resolveDeploymentMode(runtimeModeMeta(core.config)) === "testnet");

const rows = ref<HomeRow[]>([]);
const checkpoints = ref<Checkpoint[]>([]);
const payouts = ref<AttentionPayout[]>([]);
const shortfalls = ref<Shortfall[] | null>(null);
const canTopUp = ref(false);
const incidents = ref<Incident[]>([]);
const setAside = ref<any[]>([]);
const assets = ref<AssetInfo[]>([]);
const holdings = ref<{ days: string[]; holdings: { network_id: string; asset_id: string; provable: boolean; amounts: string[] | null }[] } | null>(null);
const latestItems = ref<Record<LatestKind, LatestItem[]>>({ payment: [], payout: [], sweep: [] });
const sweepsRefused = ref(false);
const balanceError = ref("");
const attentionError = ref("");
const incidentError = ref("");
const setAsideError = ref("");
const holdingsError = ref("");
const latestError = ref("");
const loading = ref(false);
const loaded = ref(false);
const now = ref(Date.now());
const openNetwork = ref<string | null>(null);
const tab = ref("all");

const hero = computed(() => homeHero(rows.value));
// Testnet's coins are valued at mainnet prices; an asset with no price is left out and named.
const heroHelper = computed(() => {
  if (hero.value.total === "—") return hero.value.unpriced.length ? "No prices" : "";
  const without = hero.value.unpriced.length ? `without ${hero.value.unpriced.join(", ")}` : "";
  if (testnet.value) return without ? `At mainnet prices, ${without}` : "At mainnet prices";
  return without ? `W${without.slice(1)}` : "";
});
const cards = computed(() => networkCards(rows.value, checkpoints.value, shortfalls.value));
const series = computed(() => (holdings.value ? treasurySeries(holdings.value.holdings, rows.value) : null));
const chart = computed(() => series.value && holdings.value
  ? stepChart(series.value.values, holdings.value.days, "the treasury", (value) => `about ${Math.round(value).toLocaleString("en-US")} dollars`,
    testnet.value ? "at today's mainnet prices" : "at today's prices")
  : null);
// Named only beside a line: with nothing charted, the empty message says it.
const chartHelper = computed(() => (chart.value && series.value?.without.length ? `Without ${series.value.without.join(", ")}` : ""));

const symbolOf = (assetId: string) => assetSymbol(assetId, rows.value, assets.value);
const lines = computed(() => attentionLines({
  shortfalls: shortfalls.value,
  canTopUp: canTopUp.value,
  payouts: payouts.value,
  coinOf: (assetId) => assets.value.find((asset) => asset.id === assetId)?.coin_id,
  symbolOf,
  payoutHref: (id) => can(core.adminUser, "withdrawals:show") ? `${CONSOLE_BASE_URL}/resource/withdrawals/show/${encodeURIComponent(id)}` : "",
  payoutsHref: `${CONSOLE_BASE_URL}/resource/withdrawals`,
}));
const attentionErrors = computed(() => [attentionError.value, incidentError.value, setAsideError.value].filter(Boolean));

// Merchants read payments and payouts; whoever may open a network also sees its sweeps.
const tabs = computed(() => [
  ...(canPayments.value || canPayouts.value ? [{ id: "all", label: "All" }] : []),
  ...(canPayments.value ? [{ id: "payment", label: "Payments" }] : []),
  ...(canPayouts.value ? [{ id: "payout", label: "Payouts" }] : []),
  ...(canNetworkPage.value && !sweepsRefused.value ? [{ id: "sweep", label: "Sweeps" }] : []),
]);
const latest = computed(() => latestRows((["payment", "payout", "sweep"] as const)
  .filter((kind) => tab.value === kind || (tab.value === "all" && kind !== "sweep"))
  .flatMap((kind) => latestItems.value[kind].map((item) => ({ kind, item }))), now.value));

let request: AbortController | undefined;
let clock: ReturnType<typeof setInterval> | undefined;
let chartTimer: ReturnType<typeof setInterval> | undefined;
let again = false;

const readJSON = (signal: AbortSignal) => async (url: string) => {
  const response = await fetch(url, { cache: "no-store", signal });
  if (!response.ok) throw Object.assign(new Error(String(response.status)), { status: response.status });
  return response.json();
};

async function readBalances(read: (url: string) => Promise<any>) {
  const reference = can(core.adminUser, "custom:reference.read");
  // The catalog names assets on its own, so a payout line keeps its unit when a balance read fails.
  const named: Promise<AssetInfo[]> = reference ? consoleCatalog(core.adminUser).then((found) => found.assets, () => []) : Promise.resolve([]);
  void named.then((catalog) => { if (catalog.length) assets.value = catalog; });
  const [body, custody, rates, catalog] = await Promise.all([
    read("/admin/api/overview/treasury"),
    read("/admin/api/treasury"),
    reference ? read("/admin/api/rates").then((value) => (Array.isArray(value.data) ? value.data : []) as Rate[]).catch(() => []) : [],
    named,
  ]);
  if (!Array.isArray(custody.networks)) throw new Error("no treasuries");
  const networks: TreasuryNetwork[] = custody.networks;
  const treasuries: TreasuryRow[] = Array.isArray(body.treasuries) ? body.treasuries : [];
  // Published together: a row never mixes this read with the last one.
  rows.value = homeBalanceRows(networks, treasuries, null, rates, Date.now(), catalog);
  assets.value = catalog;
  checkpoints.value = Array.isArray(body.checkpoints) ? body.checkpoints : [];
}

async function readHoldings() {
  if (!canBalances.value) return;
  try {
    holdings.value = await readJSON(AbortSignal.timeout(15000))("/admin/api/holdings");
    holdingsError.value = "";
  } catch {
    holdingsError.value = "Could not read the treasury's month";
  }
}

// A network's sweeps are read only while their tab is open: one call per network.
async function readSweeps() {
  if (tab.value !== "sweep" || !canNetworkPage.value) return;
  const read = readJSON(AbortSignal.timeout(15000));
  const found: LatestItem[] = [];
  const outcomes = await Promise.allSettled(cards.value.map(async (card) => {
    const body = await read(`/admin/api/sweeps/sessions?network_id=${encodeURIComponent(card.id)}`);
    for (const session of Array.isArray(body.sessions) ? body.sessions : []) {
      found.push({ id: session.id, network_id: card.id, chain_name: card.chain, network: null, title: card.name, symbol: null,
        amount: null, state: String(session.state), at: session.completed_at ?? session.opened_at });
    }
  }));
  // Until the sweep doors answer here (mainnet, or an older backend), the tab goes.
  if (outcomes.some((outcome) => outcome.status === "rejected" && (outcome.reason as { status?: number })?.status === 403)) {
    sweepsRefused.value = true;
    tab.value = "all";
  }
  latestItems.value = { ...latestItems.value, sweep: found };
}

async function refresh() {
  // A change during a read may have missed it: read once more after.
  if (loading.value) { again = true; return; }
  loading.value = true;
  request = new AbortController();
  const read = readJSON(AbortSignal.any([request.signal, AbortSignal.timeout(15000)]));
  await Promise.all([
    canBalances.value && readBalances(read).then(
      () => { balanceError.value = ""; },
      () => { balanceError.value = rows.value.length ? "Could not read balances. Showing the previous read." : "Could not read balances."; },
    ),
    canPayouts.value && read("/admin/api/overview/attention").then(
      (body) => {
        payouts.value = Array.isArray(body.withdrawals) ? body.withdrawals : [];
        shortfalls.value = Array.isArray(body.shortfalls) ? body.shortfalls : null;
        canTopUp.value = body.can_top_up === true;
        attentionError.value = "";
      },
      () => { attentionError.value = "Could not read payouts."; },
    ),
    canBalances.value && read("/admin/api/treasury-incidents").then(
      (body) => { incidents.value = Array.isArray(body.incidents) ? body.incidents : []; incidentError.value = ""; },
      () => { incidentError.value = "Could not read treasury incidents."; },
    ),
    canBalances.value && read("/admin/api/set-aside-items").then(
      (body) => { setAside.value = Array.isArray(body.items) ? body.items : []; setAsideError.value = ""; },
      () => { setAsideError.value = "Could not read set-aside items."; },
    ),
  ]);
  now.value = Date.now();
  loading.value = false;
  if (again) { again = false; void refresh(); }
}

// Latest on its own: a payments read costs seconds at airdrop scale, so a scanner's tick never asks for it.
let latestRequest: AbortController | undefined;
let latestReading = false;
let latestAgain = false;
async function refreshLatest() {
  if (latestReading) { latestAgain = true; return; }
  latestReading = true;
  latestRequest = new AbortController();
  const read = readJSON(AbortSignal.any([latestRequest.signal, AbortSignal.timeout(15000)]));
  await Promise.all([
    canPayments.value ? read("/admin/api/overview/latest/payments").then((body) => body.payments ?? []) : [],
    canPayouts.value ? read("/admin/api/overview/latest/payouts").then((body) => body.payouts ?? []) : [],
  ]).then(
    ([payment, payout]) => { latestItems.value = { ...latestItems.value, payment, payout }; latestError.value = ""; },
    () => { latestError.value = "Could not read the latest."; },
  );
  now.value = Date.now();
  latestReading = false;
  loaded.value = true;
  void readSweeps();
  if (latestAgain) { latestAgain = false; void refreshLatest(); }
}

watch(tab, () => { void readSweeps(); });

// Data arrives on change; the clock ages the times, and the month's chart is read again every 5 minutes.
onMounted(() => {
  void refresh();
  void refreshLatest();
  void readHoldings();
  clock = setInterval(() => { now.value = Date.now(); }, 30000);
  chartTimer = setInterval(() => { void readHoldings(); }, 300000);
});
onBeforeUnmount(() => {
  again = false;
  latestAgain = false;
  clearInterval(clock);
  clearInterval(chartTimer);
  request?.abort();
  latestRequest?.abort();
});
</script>
