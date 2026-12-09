<template>
  <main class="console-page">
    <!-- Payout and sweep cases, gaps and arrivals move "cases"; incidents and shortfalls move "balances". -->
    <LiveUpdates :topics="['cases']" @change="refresh(['outgoing', 'gaps', 'arrivals'])" />
    <LiveUpdates :topics="['balances']" @change="refresh(['treasury'])" />
    <div class="console-stack">
      <p v-if="!tabs.length" class="m-0 s-muted">Ask an administrator for access.</p>
      <p v-else-if="!loaded" role="status" class="cases-state s-muted">Loading…</p>
      <div v-else-if="everyReadFailed" role="alert" class="cases-state">
        <p class="cases-error">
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
          ><span><span class="sr-only">Error: </span>Cases could not be read</span>
        </p>
        <button type="button" class="s-btn" @click="refresh()">Try again</button>
      </div>
      <section v-else aria-labelledby="cases-list" class="s-card">
        <h2 id="cases-list" class="sr-only">{{ tabLabel }}</h2>
        <div class="cases-bar">
          <div role="group" aria-label="Kind of case" class="s-seg-track">
            <button
              v-for="entry in tabs"
              :key="entry.id"
              type="button"
              class="s-seg"
              :aria-pressed="tab === entry.id ? 'true' : 'false'"
              @click="tab = entry.id"
            >
              <span>{{ entry.label }}</span>
              <span v-if="counts[entry.id]" class="cases-count"
                >{{ counts[entry.id] }}{{ more[`${entry.id}:open`] ? "+" : "" }}<span class="sr-only"> open</span></span
              >
            </button>
          </div>
          <button
            type="button"
            class="s-btn cases-filters"
            :aria-expanded="filtersOpen ? 'true' : 'false'"
            aria-controls="case-filters"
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
              <path :d="ICONS.filter" />
            </svg>
            <span>Filters</span>
            <span v-if="filtersOn" class="s-num">{{ filtersOn }}<span class="sr-only"> on</span></span>
          </button>
          <button type="button" class="s-icon-btn cases-quiet" aria-label="Refresh" @click="refresh()">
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
              <path :d="ICONS.refresh" />
            </svg>
          </button>
        </div>

        <div v-if="filtersOpen" id="case-filters" class="s-rule">
          <div class="cases-filter">
            <p id="case-status" class="cases-filter-name">Status</p>
            <div role="group" aria-labelledby="case-status" class="s-seg-track">
              <button
                v-for="entry in SHOWS"
                :key="entry.id"
                type="button"
                class="s-seg"
                :aria-pressed="show === entry.id ? 'true' : 'false'"
                @click="show = entry.id"
              >
                {{ entry.label }}
              </button>
            </div>
          </div>
          <div class="cases-filter s-rule">
            <p id="case-network" class="cases-filter-name">Network</p>
            <div role="group" aria-labelledby="case-network" class="s-seg-track">
              <button
                v-for="entry in networkFilter"
                :key="entry.id"
                type="button"
                class="s-seg"
                :aria-pressed="net === entry.id ? 'true' : 'false'"
                @click="net = entry.id"
              >
                <ChainDot v-if="entry.id" :chain="entry.chain" small />
                <span>{{ entry.name }}</span>
              </button>
            </div>
            <button v-if="filtersOn" type="button" class="s-link cases-plain" @click="clearFilters">Clear</button>
          </div>
        </div>

        <div v-if="tabFailed" role="alert" class="cases-empty">
          <p class="cases-error">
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
            ><span><span class="sr-only">Error: </span>{{ tabLabel }} could not be read</span>
          </p>
          <button type="button" class="s-btn" @click="retryTab">Try again</button>
        </div>
        <template v-else>
          <div class="cases-scroll">
            <div role="table" aria-labelledby="cases-list" class="cases-table">
              <div role="rowgroup">
                <div role="row" class="cases-grid cases-head">
                  <span role="columnheader">{{ heads[0] }}</span>
                  <span role="columnheader">Network</span>
                  <span role="columnheader">{{ heads[1] }}</span>
                  <span role="columnheader" class="cases-end">{{ heads[2] }}</span>
                  <span role="columnheader" class="cases-end">{{ heads[3] }}</span>
                  <span role="columnheader"><span class="sr-only">Action</span></span>
                  <span aria-hidden="true"></span>
                </div>
              </div>
              <div role="rowgroup">
                <template v-for="row in rows" :key="row.key">
                  <div role="row" class="cases-grid cases-row">
                    <span role="rowheader" class="cases-title">
                      <button
                        type="button"
                        class="cases-go"
                        :aria-expanded="openKey === row.key ? 'true' : 'false'"
                        :aria-controls="panelId(row)"
                        @click="toggle(row)"
                      >
                        <span class="cases-clip">{{ row.title }}</span>
                      </button>
                      <span v-if="row.tag" class="cases-tag">{{ row.tag }}</span>
                    </span>
                    <span role="cell" class="cases-net"
                      ><ChainDot :chain="row.chain" small /><span class="whitespace-nowrap">{{
                        row.network
                      }}</span></span
                    >
                    <span role="cell" class="cases-mark"
                      ><StatusMark :tone="row.tone" :word="row.word" :icon="row.icon"
                    /></span>
                    <span role="cell" class="cases-amount" :class="{ 's-muted': row.amount === '—' }">{{
                      row.amount
                    }}</span>
                    <span role="cell" class="cases-when s-muted" :title="stamp(row.at)">{{
                      agoText(row.at, now)
                    }}</span>
                    <span role="cell" class="cases-act" :class="{ 'cases-none': !row.action }">
                      <a
                        v-if="row.action?.door === 'topup'"
                        :href="row.action.href"
                        class="s-btn s-btn-primary cases-above"
                        >{{ TOP_UP }}</a
                      >
                      <button
                        v-else-if="row.action"
                        type="button"
                        class="s-btn cases-above"
                        aria-haspopup="dialog"
                        @click="act(row)"
                      >
                        {{ LABELS[row.action.door] }}<span class="sr-only">, {{ row.title }}</span>
                      </button>
                    </span>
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
                      class="cases-chevron"
                    >
                      <path :d="openKey === row.key ? ICONS.up : ICONS.down" />
                    </svg>
                  </div>
                  <div v-if="openKey === row.key" role="row">
                    <div :id="panelId(row)" role="cell" class="cases-panel">
                      <dl class="cases-facts">
                        <div v-for="fact in row.facts" :key="fact.k" :class="fact.wide ? 'cases-wide' : 'cases-fact'">
                          <dt class="s-muted">{{ fact.k }}</dt>
                          <dd class="m-0">
                            <button
                              v-if="fact.copy"
                              type="button"
                              class="cases-copy"
                              :aria-label="`Copy ${fact.k.toLowerCase()} ${fact.v}`"
                              @click="copy(row, fact)"
                            >
                              <span>{{ fact.v }}</span>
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
                                <path :d="copied === `${row.key}:${fact.k}` ? ICONS.check : ICONS.copy" />
                              </svg>
                            </button>
                            <span v-else :class="fact.muted ? 's-muted' : fact.wide ? '' : 'cases-value'">{{
                              fact.v
                            }}</span>
                          </dd>
                        </div>
                      </dl>
                      <a
                        v-if="row.link"
                        :href="row.link.href"
                        class="s-link"
                        v-bind="
                          row.link.href.startsWith('https:') ? { target: '_blank', rel: 'noopener noreferrer' } : {}
                        "
                      >
                        {{ row.link.text }}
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
                          <path :d="ICONS.chevron" />
                        </svg>
                      </a>
                      <p v-if="row.ask" class="cases-ask s-muted">{{ ASK_TO_TOP_UP }}</p>
                    </div>
                  </div>
                </template>
              </div>
            </div>
          </div>
          <div v-if="!rows.length" class="cases-empty">
            <p role="status" class="m-0 font-semibold">
              {{ closedPending ? "Loading…" : show === "open" ? "No open cases" : "No cases match" }}
            </p>
            <button v-if="filtersOn" type="button" class="s-btn" @click="clearFilters">Clear filters</button>
          </div>
          <p v-else role="status" class="cases-foot">
            {{ rows.length }}{{ rowsCapped ? "+" : "" }} {{ rows.length === 1 && !rowsCapped ? "case" : "cases" }}
          </p>
        </template>
        <p class="sr-only" role="status">{{ copyStatus }}</p>
      </section>
    </div>

    <!-- One dialog for the page: it keeps its case while the lists re-read under it. -->
    <template v-if="acting?.action">
      <FailConsumedPayout
        v-if="acting.action.door === 'fail'"
        v-model:open="dialogOpen"
        :withdrawal-id="foreignKeyOf(acting.record, 'withdrawal_id') ?? ''"
        :facts="actingFacts"
        @done="refresh([acting.tab])"
      />
      <AcknowledgeIncident
        v-else-if="acting.action.door === 'ack'"
        v-model:open="dialogOpen"
        :incident-id="String(acting.record.id)"
        :facts="actingFacts"
        :kind="String(acting.record.kind ?? '')"
        @done="refresh([acting.tab])"
      />
      <ResolveCase
        v-else-if="acting.action.door === 'resolve'"
        v-model:open="dialogOpen"
        :case-id="String(acting.record.id)"
        :facts="actingFacts"
        @done="refresh([acting.tab])"
      />
      <CreditDepositGap
        v-else-if="acting.action.door === 'credit'"
        v-model:open="dialogOpen"
        bare
        :record="acting.record"
        :facts="actingFacts"
        @done="refresh([acting.tab])"
      />
      <PaymentArrivals
        v-else-if="acting.action.door === 'decide'"
        v-model:open="dialogOpen"
        bare
        :record="{ id: acting.record.transaction_id }"
        :asset="String(acting.record.chain_asset_id)"
        :facts="actingFacts"
        @done="refresh([acting.tab])"
      />
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import AcknowledgeIncident from "../components/AcknowledgeIncident.vue";
import ChainDot from "../components/ChainDot.vue";
import CreditDepositGap from "../components/CreditDepositGap.vue";
import FailConsumedPayout from "../components/FailConsumedPayout.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PaymentArrivals from "../components/PaymentArrivals.vue";
import ResolveCase from "../components/ResolveCase.vue";
import StatusMark from "../components/StatusMark.vue";
import { foreignKeyOf } from "../shared/addressDisplay";
import { can } from "../shared/can";
import { catalogResource, consoleCatalog } from "../lib/catalogData";
import { caseTabOf, type CaseTab } from "../shared/caseKinds";
import {
  CASE_HEADS,
  CLOSED_STATUSES,
  OPEN_STATUSES,
  arrivalRows,
  caseTabsFor,
  gapRows,
  incidentRows,
  openCounts,
  payoutCaseRows,
  shortfallRows,
  shownRows,
  type CaseFact,
  type CaseNetwork,
  type CaseRow,
  type CaseShow,
  type GapOutflow,
} from "../lib/cases";
import { networkTitle } from "../shared/chainHue";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { resolveDeploymentMode, runtimeModeMeta } from "../shared/deploymentMode";
import { runtimeDocsUrl } from "../shared/runbooks";
import { consoleGet } from "../shared/api";
import { inDeploymentMode } from "../shared/networkMode";
import { agoText, type AssetInfo } from "../shared/homeBalances";
import { ASK_TO_TOP_UP, TOP_UP } from "../shared/treasuryReceive";

type Row = Record<string, unknown>;
const ICONS = {
  filter: "M4 6h16M7 12h10M10 18h4",
  refresh: "M20 11a8 8 0 0 0-14.6-3.5M4 4v4h4M4 13a8 8 0 0 0 14.6 3.5M20 20v-4h-4",
  failed: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6",
  down: "M6 9.5l6 6 6-6",
  up: "M6 14.5l6-6 6 6",
  chevron: "M9.5 6l6 6-6 6",
  copy: "M9 9h10.5v10.5H9zM5 15V4.5h10.5",
  check: "M5 12.5l4.5 4.5L19 7.5",
};
const LABELS = {
  fail: "Fail payout",
  ack: "Acknowledge",
  credit: "Credit",
  decide: "Decide",
  resolve: "Resolve",
} as const;
const SHOWS: { id: CaseShow; label: string }[] = [
  { id: "open", label: "Open" },
  { id: "closed", label: "Closed" },
  { id: "all", label: "All" },
];
// A closed list is history: its newest, filtered by network on the server.
const CLOSED_LIMIT = 100;

const core = useCoreStore();
const route = useRoute();
const router = useRouter();
const modeMeta = computed(() => runtimeModeMeta(core.config));
const docs = computed(() => runtimeDocsUrl(core.config));
const tabs = computed(() => caseTabsFor(core.adminUser));
const asked = caseTabOf(route.query.tab ?? route.meta.tab);
const tab = ref<CaseTab>(tabs.value.some((entry) => entry.id === asked) ? asked : (tabs.value[0]?.id ?? "outgoing"));
const tabLabel = computed(() => tabs.value.find((entry) => entry.id === tab.value)?.label ?? "Cases");
const heads = computed(() => CASE_HEADS[tab.value]);

const show = ref<CaseShow>("open");
const net = ref("");
const filtersOpen = ref(false);
const filtersOn = computed(() => (show.value !== "open" ? 1 : 0) + (net.value ? 1 : 0));
const openKey = ref<string | null>(null);
const copied = ref<string | null>(null);
const copyStatus = ref("");
const now = ref(Date.now());

// Every tab's open cases are read (its count), and its closed ones when the filter asks for them.
const open = ref<Partial<Record<CaseTab, CaseRow[]>>>({});
const closed = ref<Partial<Record<CaseTab, CaseRow[]>>>({});
const failed = ref<Partial<Record<CaseTab, boolean>>>({});
const loaded = ref(false);
const closedPending = ref(false);
// A list read at its limit has more than it shows: its count and its footer say "+".
const more = ref<Record<string, boolean>>({});
const networks = ref(new Map<string, CaseNetwork & { network: string }>());

const counts = computed(() => openCounts(Object.values(open.value).flat()));
const rows = computed(() =>
  shownRows([...(open.value[tab.value] ?? []), ...(closed.value[tab.value] ?? [])], tab.value, show.value, net.value),
);
const rowsCapped = computed(
  () =>
    (show.value !== "closed" && more.value[`${tab.value}:open`]) ||
    (show.value !== "open" && more.value[`${tab.value}:closed`]),
);
const everyReadFailed = computed(() => tabs.value.every((entry) => failed.value[entry.id] && !open.value[entry.id]));
const closedFailed = ref<Partial<Record<CaseTab, boolean>>>({});
// A tab that never read says so; a later failed re-read keeps the last rows.
const tabFailed = computed(() =>
  show.value === "open" ? !!failed.value[tab.value] && !open.value[tab.value] : !!closedFailed.value[tab.value],
);
function retryTab() {
  if (show.value === "open") void refresh([tab.value]);
  else void readClosed(tab.value);
}
// This deployment's networks, or the ones the cases name when the network list cannot be read.
const networkFilter = computed(() => {
  const mainnet = resolveDeploymentMode(modeMeta.value) === "mainnet";
  const listed = [...networks.value]
    .filter(([, entry]) => inDeploymentMode(entry.network, mainnet))
    .map(([id, entry]) => ({ id, name: entry.name, chain: entry.chain }));
  const named = listed.length
    ? listed
    : [
        ...new Map(
          Object.values(open.value)
            .flat()
            .map((item) => [item.networkId, { id: item.networkId, name: item.network, chain: item.chain }]),
        ).values(),
      ].filter((entry) => entry.id);
  return [{ id: "", name: "All", chain: "" }, ...named.sort((a, b) => a.name.localeCompare(b.name))];
});

const panelId = (row: CaseRow) => `case-${row.key.replace(/[^A-Za-z0-9_-]/g, "-")}`;
const stamp = (at: string | null) => formatConsoleDateTime(at) || undefined;

function toggle(row: CaseRow) {
  openKey.value = openKey.value === row.key ? null : row.key;
  copied.value = null;
}

async function copy(row: CaseRow, fact: CaseFact) {
  try {
    await navigator.clipboard.writeText(fact.copy ?? "");
    copied.value = `${row.key}:${fact.k}`;
    copyStatus.value = "Copied.";
  } catch {
    copied.value = null;
    copyStatus.value = "Copy failed.";
  }
}

function clearFilters() {
  show.value = "open";
  net.value = "";
}

// The dialog's own copy of the case: a re-read under it never closes it.
const acting = ref<CaseRow | null>(null);
const dialogOpen = ref(false);
const actingFacts = computed(() =>
  acting.value
    ? [
        { k: CASE_HEADS[acting.value.tab][0], v: acting.value.title },
        { k: "Network", v: acting.value.network },
        { k: "Amount", v: acting.value.amount },
      ]
    : [],
);
function act(row: CaseRow) {
  acting.value = row;
  dialogOpen.value = true;
}
watch(dialogOpen, (value) => {
  if (!value) acting.value = null;
});

// ---- Reads, each through its own gated route ----

async function resource(
  resourceId: string,
  statuses: readonly string[],
  sort: string,
  extra: Row[] = [],
): Promise<Row[]> {
  const answer = await callAdminForthApi({
    path: "/get_resource_data",
    method: "POST",
    body: {
      source: "list",
      resourceId,
      filters: [{ field: "status", operator: "in", value: [...statuses] }, ...extra],
      sort: [{ field: sort, direction: "desc" }],
      limit: CLOSED_LIMIT,
      offset: 0,
    },
  });
  if (!answer || answer.error || !Array.isArray(answer.data))
    throw new Error(answer?.error || `${resourceId} unavailable`);
  return answer.data;
}

async function byIds(resourceId: string, ids: string[]): Promise<Map<string, Row>> {
  if (!ids.length || !can(core.adminUser, `${resourceId}:list`)) return new Map();
  const answer = await callAdminForthApi({
    path: "/get_resource_data",
    method: "POST",
    body: {
      source: "list",
      resourceId,
      filters: [{ field: "id", operator: "in", value: ids }],
      sort: [],
      limit: ids.length,
      offset: 0,
    },
  });
  if (!answer || answer.error || !Array.isArray(answer.data))
    throw new Error(answer?.error || `${resourceId} unavailable`);
  return new Map(answer.data.map((item: Row) => [String(item.id), item]));
}

const json = (path: `/${string}`) => consoleGet<any>(path);

const networkParam = (which: "open" | "closed") =>
  which === "closed" && net.value ? `&network_id=${encodeURIComponent(net.value)}` : "";
const networkFilterFor = (which: "open" | "closed"): Row[] =>
  which === "closed" && net.value ? [{ field: "blockchain_id", operator: "eq", value: net.value }] : [];

let assets: Promise<AssetInfo[]> | null = null;

type Read = { rows: CaseRow[]; more: boolean };
const full = (...lists: unknown[][]) => lists.some((list) => list.length >= CLOSED_LIMIT);

const READERS: Record<CaseTab, (which: "open" | "closed") => Promise<Read>> = {
  async outgoing(which) {
    const statuses = which === "open" ? OPEN_STATUSES : CLOSED_STATUSES;
    const [reconciliation, reorg] = await Promise.all([
      can(core.adminUser, "outbound_reconciliation_cases:list")
        ? resource(
            "outbound_reconciliation_cases",
            statuses.outbound_reconciliation_cases,
            "created_at",
            networkFilterFor(which),
          )
        : [],
      can(core.adminUser, "outbound_canonical_reorg_cases:list")
        ? resource(
            "outbound_canonical_reorg_cases",
            statuses.outbound_canonical_reorg_cases,
            "created_at",
            networkFilterFor(which),
          )
        : [],
    ]);
    const ids = [
      ...new Set(
        [...reconciliation, ...reorg]
          .map((item) => foreignKeyOf(item, "withdrawal_id"))
          .filter((id): id is string => !!id),
      ),
    ];
    // A payout's reference and amount only name the case: without them it still lists.
    const payouts = await byIds("withdrawals", ids).catch(() => new Map<string, Row>());
    return {
      rows: payoutCaseRows({
        reconciliation,
        reorg,
        payouts,
        networks: networks.value,
        viewer: core.adminUser,
        now: Date.now(),
        docs: docs.value,
      }),
      more: full(reconciliation, reorg),
    };
  },
  async treasury(which) {
    const [body, attention] = await Promise.all([
      json(`/treasury-incidents?state=${which}${networkParam(which)}`),
      which === "open" && can(core.adminUser, "withdrawals:list")
        ? json("/overview/attention").catch(() => null)
        : null,
    ]);
    const incidents = Array.isArray(body.incidents) ? body.incidents : [];
    const rows = incidentRows({
      incidents,
      networks: networks.value,
      viewer: core.adminUser,
      now: Date.now(),
      docs: docs.value,
    });
    const shortfalls = Array.isArray(attention?.shortfalls) ? attention.shortfalls : [];
    if (!shortfalls.length) return { rows, more: full(incidents) };
    const canTopUp = attention.can_top_up === true;
    // Top up names the coin when the catalog can say it; the network alone otherwise.
    if (canTopUp && !assets && can(core.adminUser, "custom:reference.read"))
      assets = consoleCatalog(core.adminUser).then(
        (found) => found.assets,
        () => [],
      );
    const catalog = canTopUp && assets ? await assets : [];
    return {
      rows: [
        ...shortfallRows({
          shortfalls,
          payouts: Array.isArray(attention.withdrawals) ? attention.withdrawals : [],
          networks: networks.value,
          canTopUp,
          coinOf: (assetId) => catalog.find((asset) => asset.id === assetId)?.coin_id,
          viewer: core.adminUser,
          now: Date.now(),
        }),
        ...rows,
      ],
      more: full(incidents),
    };
  },
  async gaps(which) {
    const statuses = which === "open" ? OPEN_STATUSES.deposit_gaps : CLOSED_STATUSES.deposit_gaps;
    const gaps = await resource("deposit_gaps", statuses, "detected_at", networkFilterFor(which));
    const waiting = which === "open" ? gaps : [];
    // The address only for its field key: without it nothing asks for one.
    const walletIds = can(core.adminUser, "field:deposit_wallets.address")
      ? [...new Set(waiting.map((gap) => foreignKeyOf(gap, "deposit_wallet_id")).filter((id): id is string => !!id))]
      : [];
    const alarms = can(core.adminUser, "deposit_gaps:show")
      ? waiting.filter((gap) => gap.kind === "ledger_above_chain")
      : [];
    const [wallets, outflows] = await Promise.all([
      byIds("deposit_wallets", walletIds).catch(() => new Map<string, Row>()),
      Promise.all(
        alarms.map(
          async (gap) =>
            [
              String(gap.id),
              await json(`/deposit-gaps/${encodeURIComponent(String(gap.id))}/outflow`).catch(() => null),
            ] as const,
        ),
      ),
    ]);
    const addresses = new Map(
      [...wallets]
        .filter(([, wallet]) => typeof wallet.address === "string")
        .map(([id, wallet]) => [id, String(wallet.address)]),
    );
    return {
      rows: gapRows({
        gaps,
        outflows: new Map<string, GapOutflow | null>(outflows),
        addresses,
        networks: networks.value,
        viewer: core.adminUser,
        now: Date.now(),
        docs: docs.value,
      }),
      more: full(gaps),
    };
  },
  async arrivals(which) {
    const body = await json(`/unrequested-arrivals?state=${which}${networkParam(which)}`);
    const arrivals = Array.isArray(body.arrivals) ? body.arrivals : [];
    return {
      rows: arrivalRows({ arrivals, viewer: core.adminUser, now: Date.now(), docs: docs.value }),
      more: full(arrivals),
    };
  },
};

async function readNetworks() {
  if (!can(core.adminUser, "blockchains:list") || networks.value.size) return;
  try {
    const rows = await catalogResource<Row>(callAdminForthApi, core.adminUser, "blockchains", "name");
    networks.value = new Map(
      rows.map((item) => [
        String(item.id),
        {
          name: networkTitle(item.name, item.network),
          chain: String(item.name ?? ""),
          network: String(item.network ?? ""),
        },
      ]),
    );
  } catch (error: unknown) {
    // Rows still name their networks from their own labels.
    console.error(`cases networks read failed: ${error instanceof Error ? error.message : String(error)}`);
  }
}

// Reads run one at a time, so an answer never lands over a newer one; signals that arrive meanwhile share one more read.
let reading: Promise<void> = Promise.resolve();
const waiting = new Set<CaseTab>();
function refresh(which: CaseTab[] = tabs.value.map((entry) => entry.id)) {
  const queued = waiting.size > 0;
  for (const id of which) if (tabs.value.some((entry) => entry.id === id)) waiting.add(id);
  if (queued || waiting.size === 0) return reading;
  reading = reading.then(async () => {
    const ids = [...waiting];
    waiting.clear();
    await readNetworks();
    await Promise.all(
      ids.map(async (id) => {
        try {
          // Read first, then merge: a spread taken before the await would drop a tab that finished meanwhile.
          const read = await READERS[id]("open");
          open.value = { ...open.value, [id]: read.rows };
          more.value = { ...more.value, [`${id}:open`]: read.more };
          failed.value = { ...failed.value, [id]: false };
        } catch (error: unknown) {
          // The last rows stay; a tab that never read says so.
          failed.value = { ...failed.value, [id]: true };
          console.error(`cases ${id} read failed: ${error instanceof Error ? error.message : String(error)}`);
        }
        if (show.value !== "open" && id === tab.value) await readClosed(id);
      }),
    );
    now.value = Date.now();
    loaded.value = true;
  });
  return reading;
}

// Only the newest ask lands: an older answer for another tab or network is dropped.
let closedAsk = 0;
async function readClosed(id: CaseTab) {
  const ask = ++closedAsk;
  closedPending.value = true;
  try {
    const read = await READERS[id]("closed");
    if (ask === closedAsk) {
      closed.value = { ...closed.value, [id]: read.rows };
      more.value = { ...more.value, [`${id}:closed`]: read.more };
      closedFailed.value = { ...closedFailed.value, [id]: false };
    }
  } catch (error: unknown) {
    if (ask === closedAsk) closedFailed.value = { ...closedFailed.value, [id]: true };
    console.error(`cases closed ${id} read failed: ${error instanceof Error ? error.message : String(error)}`);
  } finally {
    if (ask === closedAsk) closedPending.value = false;
  }
}

watch(tab, (value) => {
  openKey.value = null;
  void router.replace({ query: { ...route.query, tab: value } });
  if (show.value !== "open") void readClosed(value);
});
watch([show, net], ([value], [before]) => {
  openKey.value = null;
  // Closed cases are read on demand: when first asked for, and again for another network.
  if (value !== "open") void readClosed(tab.value);
  else if (before !== "open") closed.value = {};
});

let clock: ReturnType<typeof setInterval> | undefined;
onMounted(() => {
  if (!tabs.value.length) return;
  void refresh();
  clock = setInterval(() => {
    now.value = Date.now();
  }, 30000);
});
onBeforeUnmount(() => clearInterval(clock));
</script>

<style scoped>
.cases-state {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  margin: 0;
  padding: 12px 16px;
  border-radius: 10px;
  background: #151c23;
}
.cases-error {
  flex: 1 1 260px;
  min-width: 0;
  margin: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  font-weight: 600;
}
.cases-error svg {
  flex: none;
}
.cases-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  padding: 12px 16px;
}
.cases-count {
  color: #9aa7b4;
  font-weight: 400;
  font-variant-numeric: tabular-nums;
}
.cases-filters {
  margin-left: auto;
}
.cases-quiet:hover {
  color: #e9eef4;
}
.cases-filter {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  padding: 12px 16px;
}
.cases-filter-name {
  margin: 0;
  min-width: 64px;
  font-weight: 600;
}
.cases-plain {
  justify-content: center;
  min-width: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  font: inherit;
  font-weight: 600;
  cursor: pointer;
}

.cases-scroll {
  position: relative;
  overflow-x: auto;
}
.cases-table {
  min-width: 900px;
}
.cases-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.3fr) minmax(0, 1.2fr) minmax(0, 1.2fr) minmax(0, 1fr) minmax(0, 0.8fr) 128px 16px;
  align-items: center;
  gap: 16px;
}
.cases-head {
  padding: 12px 16px 8px;
  border-top: 1px solid #212b35;
  color: #9aa7b4;
}
.cases-end,
.cases-amount,
.cases-when {
  text-align: right;
}
.cases-row {
  position: relative;
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.cases-row:hover {
  background: #1c242d;
}
.cases-title {
  display: flex;
  min-width: 0;
}
/* The row's name is its button; the click area is the whole row, and a control in the row sits above it. */
.cases-go {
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
.cases-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.cases-above {
  position: relative;
  z-index: 1;
}
.cases-clip {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.cases-tag {
  display: inline-flex;
  align-items: center;
  flex: none;
  align-self: center;
  min-height: 24px;
  margin-left: 8px;
  padding: 0 8px;
  border-radius: 8px;
  background: #1c242d;
  color: #9aa7b4;
  white-space: nowrap;
}
.cases-net {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
.cases-mark {
  display: flex;
  align-items: center;
  min-width: 0;
}
.cases-amount {
  white-space: nowrap;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.cases-when {
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.cases-act {
  display: flex;
  justify-content: flex-end;
  min-width: 0;
}
.cases-chevron {
  justify-self: end;
}
.cases-panel {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  justify-content: space-between;
  gap: 8px 24px;
  padding: 4px 16px 16px;
}
.cases-facts {
  flex: 1 1 320px;
  min-width: 0;
  margin: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 16px 24px;
}
.cases-fact {
  flex: 0 1 160px;
  min-width: 0;
}
.cases-wide {
  flex: 1 1 100%;
  min-width: 0;
}
.cases-value {
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
/* A value that copies: the 44px target sits on a 20px text line. */
.cases-copy {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  max-width: 100%;
  min-height: 44px;
  margin: -12px 0;
  padding: 0;
  border: 0;
  background: transparent;
  color: #9aa7b4;
  font: inherit;
  font-weight: 600;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
  cursor: pointer;
}
.cases-copy span {
  color: #e9eef4;
}
.cases-copy:hover {
  color: #e9eef4;
}
.cases-ask {
  display: flex;
  align-items: center;
  min-height: 44px;
  margin: 0;
}
.cases-empty {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  padding: 12px 16px;
  border-top: 1px solid #212b35;
}
.cases-foot {
  display: flex;
  align-items: center;
  min-height: 52px;
  box-sizing: border-box;
  margin: 0;
  padding: 4px 16px;
  border-top: 1px solid #212b35;
  color: #9aa7b4;
  font-variant-numeric: tabular-nums;
}

@media (max-width: 819px) {
  /* Rows take two lines: name and amount, then network and status; the action takes its own line; the head and When go. */
  .cases-table {
    min-width: 0;
  }
  .cases-head,
  .cases-when,
  .cases-chevron {
    display: none;
  }
  .cases-row.cases-grid {
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 0 12px;
    padding: 4px 16px 12px;
  }
  .cases-title {
    grid-area: 1 / 1;
  }
  .cases-amount {
    grid-area: 1 / 2;
  }
  .cases-net {
    grid-area: 2 / 1;
  }
  .cases-mark {
    grid-area: 2 / 2;
    justify-self: end;
  }
  .cases-act {
    grid-column: 1 / -1;
    padding-top: 12px;
  }
  .cases-act.cases-none {
    display: none;
  }
}
</style>
