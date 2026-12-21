<template>
  <main class="console-page" :aria-busy="loading">
    <LiveUpdates :topics="['balances', 'payouts', 'sync']" @change="refresh" />
    <LiveUpdates :topics="['transactions', 'payouts']" @change="refreshLatest" />
    <LiveUpdates :topics="['sweeps']" @change="readSweeps" />
    <PageHeader title="Home">
      <template v-if="canReceive" #actions>
        <a :href="`${CONSOLE_BASE_URL}/receive`" class="s-btn">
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
            <path d="M12 4v11M7 10l5 5 5-5M5 20h14" />
          </svg>
          Receive
        </a>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p v-if="!canBalances && !canPayouts && !canPayments" class="s-muted">Ask an administrator for access.</p>
      <template v-else>
        <TreasuryBindingBanner
          v-if="canBalances"
          :bindings="bindings"
          :names="networkNames"
          :may-rebind="mayRebind"
          @rebound="refresh"
        />
        <p v-if="bindingError" role="alert" class="s-bad m-0">{{ bindingError }}</p>
        <section v-if="canBalances" aria-labelledby="home-custody" class="s-tiles">
          <Tile
            class="flex-[1_1_300px]"
            heading-id="home-custody"
            label="In custody"
            :figure="hero.total"
            :note="heroNote"
            :rows="[{ label: 'In customer addresses', value: hero.deposits }]"
          />
          <StepChart
            class="flex-[2.2_1_420px]"
            title-id="home-chart"
            title="Treasury"
            :chart="chart"
            :empty="holdingsError || chartEmpty"
            :total="series?.usd.length ? dollars(series.usd[series.usd.length - 1]) : ''"
            :axis-text="axisDollars"
            :days="series?.days ?? []"
            :helper="testnet ? 'UTC days · mainnet closing prices' : 'UTC days · closing prices'"
            :marks="marks"
            :marks-label="`Treasury per ${homeUnit}, past ${series?.days.length ?? 0} days. Left and right arrows move between ${homeUnit}s, Enter opens the ${homeUnit}.`"
            @plot-width="homePlot = $event"
          >
            <template #controls>
              <Segmented v-model="homeRange" label="Range" :options="RANGE_OPTIONS" />
            </template>
          </StepChart>
        </section>
        <p v-if="balanceError" role="alert" class="s-bad m-0">{{ balanceError }}</p>

        <section
          v-if="lines.length || incidents.length || setAside.length || attentionErrors.length"
          aria-labelledby="home-attention"
        >
          <h2 id="home-attention" class="sr-only">Needs attention</h2>
          <p v-for="message in attentionErrors" :key="message" role="alert" class="s-bad mb-2 mt-0">{{ message }}</p>
          <ul role="list" class="s-lines">
            <AttentionLine
              v-for="line in lines"
              :key="line.key"
              :what="line.what"
              :short="line.short"
              :detail="line.detail"
              :href="line.href"
              :tone="line.tone"
            >
              <a v-if="line.topUp" :href="`${CONSOLE_BASE_URL}${line.topUp}`" class="s-btn s-btn-primary">Top up</a>
              <p v-else-if="line.ask" class="s-muted m-0">{{ ASK_TO_TOP_UP }}</p>
            </AttentionLine>
            <TreasuryIncidents :incidents="incidents" @acknowledged="refresh" />
            <SetAsideItems :items="setAside" @returned="refresh" @changed="refresh" />
          </ul>
        </section>
        <!-- A quiet line after what needs a person, once Home has read that, so the list never pushes it down. -->
        <p v-if="approvalLine && readOnce" class="s-muted m-0 text-sm">
          {{ approvalLine }} <a :href="`${CONSOLE_BASE_URL}${PAYOUT_APPROVAL_PAGE}`" class="s-link">Review</a>
        </p>

        <section v-if="canBalances && cards.length" aria-labelledby="home-networks" class="s-list">
          <h2 id="home-networks" class="s-list-title">Networks</h2>
          <ul role="list" class="m-0 list-none p-0">
            <DisclosureRow
              v-for="card in cards"
              :key="card.id"
              :panel-id="`home-net-${card.id}`"
              :open="openNetwork === card.id"
              :name="card.name"
              :chain="card.chain"
              :word="card.word"
              :tone="card.tone"
              :value="card.value"
              :spark="sparks[card.id]?.path"
              :trend="sparks[card.id]?.trend"
              @toggle="openNetwork = openNetwork === card.id ? null : card.id"
            >
              <ul role="list" :aria-label="`${card.name} holds`">
                <li v-for="hold in card.holds" :key="hold">{{ hold }}</li>
              </ul>
              <div class="flex flex-wrap items-center gap-x-4 gap-y-1">
                <a
                  v-if="canNetworkPage"
                  :href="`${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(card.id)}`"
                  class="s-link"
                >
                  Open network page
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
                </a>
                <a
                  v-if="canReceive"
                  :href="`${CONSOLE_BASE_URL}/receive?network=${encodeURIComponent(card.id)}`"
                  class="s-btn"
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
                    <path d="M12 4v11M7 10l5 5 5-5M5 20h14" />
                  </svg>
                  Receive<span class="sr-only"> on {{ card.name }}</span>
                </a>
              </div>
              <p
                v-for="note in card.notes"
                :key="note.text"
                class="s-note m-0"
                :class="NOTE_TONES[note.tone]"
                :title="note.title"
              >
                {{ note.text }}
              </p>
            </DisclosureRow>
          </ul>
        </section>

        <section v-if="tabs.length" aria-labelledby="home-latest" class="s-list home-latest">
          <div class="s-list-head">
            <h2 id="home-latest" class="s-list-title">Latest</h2>
            <div class="home-latest-controls">
              <label v-if="canBalances && tab === 'all'" class="home-latest-treasury"
                ><input v-model="withTreasury" type="checkbox" />Include treasury</label
              >
              <Segmented v-model="tab" label="Show" :options="tabs" />
            </div>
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
                  <span aria-hidden="true"></span>
                </div>
              </div>
              <div role="rowgroup">
                <div v-for="row in latest" :key="row.key" role="row" class="s-grid s-trow home-latest-row">
                  <span role="cell" class="font-medium">
                    <RouterLink v-if="row.href" :to="row.href" class="home-latest-go"
                      >{{ row.type }}<span class="sr-only">, {{ row.network }}, {{ row.amount }}</span></RouterLink
                    >
                    <template v-else>{{ row.type }}</template>
                  </span>
                  <span role="cell" class="flex min-w-0 items-center gap-2.5"
                    ><ChainDot :chain="row.chain" small /><span class="whitespace-nowrap">{{ row.network }}</span></span
                  >
                  <span role="cell"><StatusMark :tone="row.tone" :word="row.word" :icon="row.icon" /></span>
                  <span role="cell" class="s-value">{{ row.amount }}</span>
                  <span role="cell" class="s-end s-muted s-when whitespace-nowrap">{{ row.ago }}</span>
                  <svg
                    v-if="row.href"
                    width="16"
                    height="16"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    stroke-width="2"
                    stroke-linecap="round"
                    stroke-linejoin="round"
                    aria-hidden="true"
                    class="home-latest-chev"
                  >
                    <path d="M9.5 6l6 6-6 6" />
                  </svg>
                </div>
              </div>
            </div>
            <p v-if="!latest.length" role="status" class="s-muted m-0 px-4 py-4">
              {{ latestError || (loaded ? "Nothing yet" : "Loading…") }}
            </p>
          </div>
        </section>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import PageHeader from "../components/PageHeader.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import Tile from "../components/Tile.vue";
import StepChart from "../components/StepChart.vue";
import AttentionLine from "../components/AttentionLine.vue";
import DisclosureRow from "../components/DisclosureRow.vue";
import Segmented from "../components/Segmented.vue";
import StatusMark from "../components/StatusMark.vue";
import ChainDot from "../components/ChainDot.vue";
import TreasuryIncidents from "../components/TreasuryIncidents.vue";
import SetAsideItems from "../components/SetAsideItems.vue";
import TreasuryBindingBanner from "../components/TreasuryBindingBanner.vue";
import { REBIND_DOOR, type TreasuryBinding } from "../shared/treasuryBinding";
import {
  PAYOUT_APPROVAL_PAGE,
  PAYOUT_LIMITS_DOOR,
  approvalHomeLine,
  approvalSettingsOf,
} from "../shared/payoutApproval";
import { can } from "../shared/can";
import { consoleCatalog } from "../lib/catalogData";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { resolveDeploymentMode, runtimeModeMeta } from "../shared/deploymentMode";
import {
  assetSymbol,
  attentionLines,
  homeBalanceRows,
  homeHero,
  latestRows,
  networkCards,
  totalNote,
  dayCloses,
  pricedDays,
  treasuryDays,
  type CloseRow,
  type Holding,
  type ApprovalWait,
  type AssetInfo,
  type AttentionPayout,
  type Checkpoint,
  type HomeRow,
  type LatestItem,
  type LatestKind,
  type TreasuryRow,
} from "../shared/homeBalances";
import { stepChart } from "../lib/stepChart";
import { dayCounts, dollarChange, dollars, listHref, markGroups, sparklines, treasuryColumns } from "../lib/chartMarks";
import { ASK_TO_TOP_UP, RECEIVE_KEY, type Shortfall } from "../shared/treasuryReceive";
import type { Incident } from "../lib/treasuryIncidents";
import type { SweepRow } from "../shared/sweeps";
import type { TreasuryNetwork } from "../shared/treasuryCount";
import type { Rate } from "../shared/rates";
import { consoleGet, consoleReply } from "../shared/api";
import { readModesOf, type ReadMode } from "../shared/readModes";

// Not toneClass: a note is text on a card, so its colour is the tone's word colour.
const NOTE_TONES: Record<string, string> = {
  positive: "s-good",
  warning: "s-warn",
  negative: "s-bad",
  neutral: "s-muted",
};

const core = useCoreStore();
const canBalances = computed(() => can(core.adminUser, "custom:balances.read"));
const canPayouts = computed(() => can(core.adminUser, "withdrawals:list"));
const canPayments = computed(() => can(core.adminUser, "payments:list"));
const canReceive = computed(() => can(core.adminUser, RECEIVE_KEY));
const canNetworkPage = computed(() => can(core.adminUser, "blockchains:show"));
const mayRebind = computed(() => can(core.adminUser, REBIND_DOOR));
const testnet = computed(() => resolveDeploymentMode(runtimeModeMeta(core.config)) === "testnet");

const rows = ref<HomeRow[]>([]);
const checkpoints = ref<Checkpoint[]>([]);
const payouts = ref<AttentionPayout[]>([]);
// Networks read cheaply on a small node plan: a warning each, first in Needs attention.
const readModes = ref<ReadMode[]>([]);
const approval = ref<ApprovalWait | null>(null);
const shortfalls = ref<Shortfall[] | null>(null);
const canTopUp = ref(false);
const incidents = ref<Incident[]>([]);
const setAside = ref<any[]>([]);
const bindings = ref<TreasuryBinding[]>([]);
const bindingError = ref("");
const assets = ref<AssetInfo[]>([]);
const holdings = ref<{
  days: string[];
  holdings: Holding[];
  closes: CloseRow[];
  counts: { network_id: string; asset_id: string; day: string; transactions: number }[];
} | null>(null);
const latestItems = ref<Record<LatestKind, LatestItem[]>>({ payment: [], payout: [], sweep: [], treasury: [] });
const sweepsRefused = ref(false);
const balanceError = ref("");
const attentionError = ref("");
const incidentError = ref("");
const setAsideError = ref("");
const holdingsError = ref("");
const latestError = ref("");
const loading = ref(false);
const readOnce = ref(false);
const loaded = ref(false);
const now = ref(Date.now());
const openNetwork = ref<string | null>(null);
const tab = ref("all");
// The payout approval's quiet line, for whoever may change it: what holds every payout, or the unreviewed defaults.
const approvalLine = ref("");

async function readApproval() {
  if (!can(core.adminUser, PAYOUT_LIMITS_DOOR)) return;
  try {
    const reply = await consoleReply("GET", "/payout-approval");
    approvalLine.value = reply.ok ? approvalHomeLine(approvalSettingsOf(reply.body)) : "";
  } catch {
    approvalLine.value = "";
  }
}
onMounted(readApproval);

const hero = computed(() => homeHero(rows.value));
// A coin held with no price is left out of the total, one priced from one source counted: only then a mark beside it
// says so (and, on testnet, the prices).
const heroNote = computed(() => totalNote(hero.value, testnet.value));
const cards = computed(() => networkCards(rows.value, checkpoints.value, shortfalls.value));
// The banner names a network as its card does.
const networkNames = computed(() => Object.fromEntries(cards.value.map((card) => [card.id, card.name])));
const series = computed(() => {
  const read = holdings.value;
  return read ? pricedDays(read.days, treasuryDays(read.holdings, read.days, dayCloses(read.days, read.closes))) : null;
});
const chart = computed(() =>
  series.value
    ? stepChart(
        series.value.usd,
        series.value.days,
        "the treasury",
        (value) => `about ${Math.round(value).toLocaleString("en-US")} dollars`,
        testnet.value ? "at each day's mainnet closing price" : "at each day's closing price",
      )
    : null,
);
// Held, but no day has a price yet: the daily closes start with the first fresh rate.
const chartEmpty = computed(() =>
  holdings.value?.holdings.some((entry) => entry.provable) ? "No daily price yet" : "Nothing to chart yet",
);
const RANGE_OPTIONS = [
  { id: "7", label: "7 days" },
  { id: "30", label: "30 days" },
];
const homeRange = ref("30");
const axisDollars = (value: number) =>
  `$${value >= 1000 ? `${Number((value / 1000).toPrecision(3))}k` : Number(value.toPrecision(3))}`;
// Each network's line over the days the chart draws, on the scale every row shares.
const sparks = computed(() => {
  const read = holdings.value;
  const drawn = series.value;
  if (!read || !drawn?.days.length) return {};
  const offset = read.days.length - drawn.days.length;
  const closes = dayCloses(read.days, read.closes);
  return sparklines(
    Object.fromEntries(
      cards.value.map((card) => [
        card.id,
        treasuryDays(
          read.holdings.filter((entry) => entry.network_id === card.id),
          read.days,
          closes,
        )
          .slice(offset)
          .map((day) => day?.usd ?? 0),
      ]),
    ),
  );
});
// The plot's width, and a mark a day where each gets 44 px, else a week.
const homePlot = ref(0);
const homeGroups = computed(() => markGroups(series.value?.days.length ?? 0, homePlot.value));
const homeUnit = computed(() => (homeGroups.value.length < (series.value?.days.length ?? 0) ? "week" : "day"));
// A mark opens the treasury's movements in its days, as many as it counts, to a viewer who may list them.
const marks = computed(() => {
  const drawn = series.value;
  if (!drawn?.days.length) return undefined;
  const counts = dayCounts(
    drawn.days,
    (holdings.value?.counts ?? []).map((row) => ({ day: row.day, count: row.transactions })),
  );
  return treasuryColumns({
    days: drawn.days,
    today: new Date().toISOString().slice(0, 10),
    shown: drawn.usd.map(dollars),
    change: (from, to) => (from ? dollarChange(drawn.usd[to] - drawn.usd[from - 1]) : null),
    carried: drawn.from,
    counts,
    href: can(core.adminUser, "wallet_transactions:list")
      ? (from, to) => listHref("transactions", { from, to }, { scope: { treasury: "1" } })
      : null,
    groups: homeGroups.value,
  });
});

const symbolOf = (assetId: string) => assetSymbol(assetId, rows.value, assets.value);
const lines = computed(() =>
  attentionLines({
    shortfalls: shortfalls.value,
    canTopUp: canTopUp.value,
    payouts: payouts.value,
    approval: approval.value,
    now: now.value,
    coinOf: (assetId) => assets.value.find((asset) => asset.id === assetId)?.coin_id,
    symbolOf,
    payoutHref: (id) =>
      can(core.adminUser, "withdrawals:show")
        ? `${CONSOLE_BASE_URL}/resource/withdrawals/show/${encodeURIComponent(id)}`
        : "",
    payoutsHref: `${CONSOLE_BASE_URL}/resource/withdrawals`,
    readModes: readModes.value,
  }),
);
const attentionErrors = computed(() =>
  [attentionError.value, incidentError.value, setAsideError.value].filter(Boolean),
);

// Merchants read payments and payouts; whoever may open a network also sees its sweeps.
const tabs = computed(() => [
  ...(canPayments.value || canPayouts.value ? [{ id: "all", label: "All" }] : []),
  ...(canPayments.value ? [{ id: "payment", label: "Payments" }] : []),
  ...(canPayouts.value ? [{ id: "payout", label: "Payouts" }] : []),
  ...(canNetworkPage.value && !sweepsRefused.value ? [{ id: "sweep", label: "Sweeps" }] : []),
]);
// All takes in the treasury's own movements while the box is ticked, as this browser remembers it for this account (by its
// id, which grants nothing): ticked by default.
const TREASURY_KEY = `fiatless.home.latest.treasury.${String(core.adminUser?.dbUser?.id ?? "")}`;
function rememberedTreasury(): boolean {
  try {
    return localStorage.getItem(TREASURY_KEY) !== "off";
  } catch {
    return true;
  }
}
const withTreasury = ref(rememberedTreasury());
watch(withTreasury, (on) => {
  try {
    localStorage.setItem(TREASURY_KEY, on ? "on" : "off");
  } catch {
    /* the choice lasts this page */
  }
  void refreshLatest();
});
const shown = (kind: LatestKind) =>
  tab.value === kind ||
  (tab.value === "all" &&
    (kind === "payment" || kind === "payout" || (kind === "treasury" && withTreasury.value && canBalances.value)));
// A row opens its own page for a viewer who may; a sweep's is its network's.
const PAGES: Record<LatestKind, [string, (item: LatestItem) => string]> = {
  payment: ["payments:show", (item) => `/resource/payments/show/${encodeURIComponent(item.id)}`],
  payout: ["withdrawals:show", (item) => `/resource/withdrawals/show/${encodeURIComponent(item.id)}`],
  sweep: ["blockchains:show", (item) => `/resource/blockchains/show/${encodeURIComponent(item.network_id)}`],
  treasury: ["wallet_transactions:show", (item) => `/resource/wallet_transactions/show/${encodeURIComponent(item.id)}`],
};
const hrefOf = (kind: LatestKind, item: LatestItem) =>
  can(core.adminUser, PAGES[kind][0]) ? PAGES[kind][1](item) : "";
const latest = computed(() =>
  latestRows(
    (["payment", "payout", "sweep", "treasury"] as const)
      .filter(shown)
      .flatMap((kind) => latestItems.value[kind].map((item) => ({ kind, item }))),
    now.value,
    hrefOf,
  ),
);

let request: AbortController | undefined;
let clock: ReturnType<typeof setInterval> | undefined;
let chartTimer: ReturnType<typeof setInterval> | undefined;
let again = false;

// The page's own abort (a newer read) beside the client's deadline; a refusal keeps its status (ConsoleError).
const readJSON = (signal: AbortSignal) => (path: `/${string}`) => consoleGet<any>(path, { signal });

async function readBalances(read: ReturnType<typeof readJSON>) {
  const reference = can(core.adminUser, "custom:reference.read");
  // The catalog names assets on its own, so a payout line keeps its unit when a balance read fails.
  const named: Promise<AssetInfo[]> = reference
    ? consoleCatalog(core.adminUser).then(
        (found) => found.assets,
        () => [],
      )
    : Promise.resolve([]);
  void named.then((catalog) => {
    if (catalog.length) assets.value = catalog;
  });
  const [body, custody, rates, catalog] = await Promise.all([
    read("/overview/treasury"),
    read("/treasury"),
    reference
      ? read("/rates")
          .then((value) => (Array.isArray(value.data) ? value.data : []) as Rate[])
          .catch(() => [])
      : [],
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
    holdings.value = await readJSON(AbortSignal.timeout(15000))(`/holdings?days=${homeRange.value}`);
    holdingsError.value = "";
  } catch {
    holdingsError.value = "Could not read the treasury's days";
  }
}
watch(homeRange, () => void readHoldings());

// A network's sweeps are read only while their tab is open: one call per network. A gas top-up is no sweep of its own.
async function readSweeps() {
  if (tab.value !== "sweep" || !canNetworkPage.value) return;
  const read = readJSON(AbortSignal.timeout(15000));
  const found: LatestItem[] = [];
  const outcomes = await Promise.allSettled(
    cards.value.map(async (card) => {
      const body = await read(`/sweeps?network_id=${encodeURIComponent(card.id)}`);
      for (const sweep of (Array.isArray(body.sweeps) ? body.sweeps : []) as SweepRow[]) {
        if (sweep.kind === "gas_top_up") continue;
        found.push({
          id: sweep.id,
          network_id: card.id,
          chain_name: card.chain,
          network: null,
          title: card.name,
          symbol: sweep.symbol,
          amount: sweep.amount,
          state: sweep.status,
          sent: sweep.sent,
          failure_code: sweep.failure_code,
          waiting_code: sweep.waiting_code,
          at: sweep.completed_at ?? sweep.created_at,
        });
      }
    }),
  );
  // Until the sweep doors answer here (mainnet, or an older backend), the tab goes.
  if (
    outcomes.some((outcome) => outcome.status === "rejected" && (outcome.reason as { status?: number })?.status === 403)
  ) {
    sweepsRefused.value = true;
    tab.value = "all";
  }
  latestItems.value = { ...latestItems.value, sweep: found };
}

async function refresh() {
  // A change during a read may have missed it: read once more after.
  if (loading.value) {
    again = true;
    return;
  }
  loading.value = true;
  request = new AbortController();
  const read = readJSON(AbortSignal.any([request.signal, AbortSignal.timeout(15000)]));
  // A success callback that throws must not leave loading set: every later refresh would only mark itself again.
  try {
    await Promise.all([
      canBalances.value &&
        readBalances(read).then(
          () => {
            balanceError.value = "";
          },
          () => {
            balanceError.value = rows.value.length
              ? "Could not read balances. Showing the previous read."
              : "Could not read balances.";
          },
        ),
      canPayouts.value &&
        read("/overview/attention").then(
          (body) => {
            payouts.value = Array.isArray(body.withdrawals) ? body.withdrawals : [];
            approval.value = body.approval && Number.isSafeInteger(body.approval.waiting) ? body.approval : null;
            shortfalls.value = Array.isArray(body.shortfalls) ? body.shortfalls : null;
            canTopUp.value = body.can_top_up === true;
            readModes.value = readModesOf(body.read_modes);
            attentionError.value = "";
          },
          () => {
            attentionError.value = "Could not read payouts.";
          },
        ),
      canBalances.value &&
        read("/treasury-incidents").then(
          (body) => {
            incidents.value = Array.isArray(body.incidents) ? body.incidents : [];
            incidentError.value = "";
          },
          () => {
            incidentError.value = "Could not read treasury incidents.";
          },
        ),
      canBalances.value &&
        read("/treasury-bindings").then(
          (body) => {
            bindings.value = Array.isArray(body.networks) ? body.networks : [];
            bindingError.value = "";
          },
          () => {
            bindingError.value = "Could not read the treasury bindings.";
          },
        ),
      canBalances.value &&
        read("/set-aside-items").then(
          (body) => {
            setAside.value = Array.isArray(body.items) ? body.items : [];
            setAsideError.value = "";
          },
          () => {
            setAsideError.value = "Could not read set-aside items.";
          },
        ),
    ]);
    now.value = Date.now();
  } finally {
    loading.value = false;
    readOnce.value = true;
    if (again) {
      again = false;
      void refresh();
    }
  }
}

// Latest on its own: a payments read costs seconds at airdrop scale, so a scanner's tick never asks for it.
let latestRequest: AbortController | undefined;
let latestReading = false;
let latestAgain = false;
async function refreshLatest() {
  if (latestReading) {
    latestAgain = true;
    return;
  }
  latestReading = true;
  latestRequest = new AbortController();
  const read = readJSON(AbortSignal.any([latestRequest.signal, AbortSignal.timeout(15000)]));
  await Promise.all([
    canPayments.value ? read("/overview/latest/payments").then((body) => body.payments ?? []) : [],
    canPayouts.value ? read("/overview/latest/payouts").then((body) => body.payouts ?? []) : [],
    canBalances.value && withTreasury.value
      ? read("/overview/latest/treasury").then((body) => body.treasury ?? [])
      : [],
  ]).then(
    ([payment, payout, treasury]) => {
      latestItems.value = { ...latestItems.value, payment, payout, treasury };
      latestError.value = "";
    },
    () => {
      latestError.value = "Could not read the latest.";
    },
  );
  now.value = Date.now();
  latestReading = false;
  loaded.value = true;
  void readSweeps();
  if (latestAgain) {
    latestAgain = false;
    void refreshLatest();
  }
}

watch(tab, () => {
  void readSweeps();
});

// Data arrives on change; the clock ages the times, and the treasury chart is read again every 5 minutes.
onMounted(() => {
  void refresh();
  void refreshLatest();
  void readHoldings();
  clock = setInterval(() => {
    now.value = Date.now();
  }, 30000);
  chartTimer = setInterval(() => {
    void readHoldings();
  }, 300000);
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

<style scoped>
/* Latest: a sixth track for the chevron; a row with a page is one link, its type's, stretched over the row. */
.home-latest-controls {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
}
.home-latest-treasury {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-height: 44px;
  color: #e9eef4;
  cursor: pointer;
}
/* The input is the 44px target around its 16px box, as WebhookEvents.vue draws one; its ring circles the box. */
.home-latest-treasury input {
  appearance: none;
  display: inline-grid;
  place-content: center;
  flex: none;
  width: 44px;
  height: 44px;
  margin: 0 -14px;
  cursor: pointer;
}
.home-latest-treasury input::before {
  content: "";
  box-sizing: border-box;
  width: 16px;
  height: 16px;
  border: 1px solid #6b7785;
  border-radius: 4px;
}
.home-latest-treasury input:checked::before {
  border-color: #e9eef4;
  background: #e9eef4 center / 12px no-repeat
    url("data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='%230B1015' stroke-width='3' stroke-linecap='round' stroke-linejoin='round'><path d='M5 12.5l4.5 4.5L19 7.5'/></svg>");
}
.home-latest-treasury input:focus-visible {
  outline-offset: -12px;
}
@media (forced-colors: active) {
  .home-latest-treasury input {
    appearance: auto;
    width: 16px;
    height: 16px;
    margin: 0;
  }
  .home-latest-treasury input::before {
    display: none;
  }
}
.home-latest .s-grid {
  grid-template-columns: minmax(0, 0.8fr) minmax(0, 1.2fr) minmax(0, 1.2fr) minmax(0, 1fr) minmax(0, 0.8fr) 16px;
}
.home-latest-row {
  position: relative;
}
.home-latest-row:has(.home-latest-go):hover {
  background: #1c242d;
}
.home-latest-go {
  display: inline-flex;
  align-items: center;
  min-block-size: 44px;
  min-inline-size: 44px;
  color: inherit;
  text-decoration: none;
}
.home-latest-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.home-latest-chev {
  justify-self: end;
  color: #9aa7b4;
}
@media (max-width: 819px) {
  .home-latest .s-trow.s-grid {
    grid-template-columns: minmax(0, 1fr) auto 16px;
  }
  .home-latest .s-trow > .home-latest-chev {
    grid-area: 1 / 3 / 3 / 4;
    align-self: center;
  }
}
</style>
