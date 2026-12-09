<template>
  <main class="console-page">
    <template v-if="state === 'ready'">
      <LiveUpdates :topics="['prices']" @change="readPrices" />
      <LiveUpdates :topics="['sweeps']" @change="refresh(true)" />
    </template>
    <PageHeader title="Assets">
      <template v-if="mayAddToken" #actions
        ><AddToken :admin-user="user" trigger="button" @done="refresh(true)"
      /></template>
    </PageHeader>
    <div class="console-stack">
      <p v-if="!mayRead" class="s-muted m-0">Ask an administrator for access.</p>
      <p v-else-if="state === 'loading'" role="status" class="assets-state s-muted">Loading…</p>
      <div v-else-if="state === 'error'" role="alert" class="assets-state">
        <p class="assets-error">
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
          ><span><span class="sr-only">Error: </span>Assets could not be read</span>
        </p>
        <button type="button" class="s-btn" @click="load">Try again</button>
      </div>
      <template v-else>
        <p v-if="pricesFailed" class="assets-state font-semibold">
          <svg
            width="20"
            height="20"
            viewBox="0 0 24 24"
            fill="none"
            stroke="#F2B45C"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
            aria-hidden="true"
            class="flex-none"
          >
            <path :d="ICONS.warning" />
          </svg>
          <span><span class="sr-only">Warning: </span>Prices unavailable</span>
        </p>
        <section aria-labelledby="assets-list" class="s-card">
          <h2 id="assets-list" class="sr-only">All assets</h2>
          <div class="assets-bar">
            <div class="assets-search">
              <label for="assets-q" class="sr-only">Search assets</label>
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
                <path :d="ICONS.search" />
              </svg>
              <input
                id="assets-q"
                v-model="search"
                type="search"
                class="s-field"
                placeholder="Name or symbol"
                autocomplete="off"
                spellcheck="false"
                @input="openId = ''"
              />
            </div>
            <Segmented v-model="pricing" label="Price" :options="PRICING" @update:model-value="openId = ''" />
            <button
              ref="moreButton"
              type="button"
              class="s-icon-btn assets-more"
              popovertarget="assets-more-list"
              aria-label="More actions"
              :aria-expanded="moreOpen ? 'true' : 'false'"
              aria-controls="assets-more-list"
            >
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="3"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path :d="ICONS.more" />
              </svg>
            </button>
            <!-- In the top layer, so the card's scroll box clips nothing; an item closes the list. -->
            <div
              id="assets-more-list"
              ref="moreList"
              popover
              class="s-pop assets-more-list"
              @toggle="moreOpen = $event.newState === 'open'"
              @click="chose"
            >
              <ul role="list" class="m-0 list-none p-0">
                <li><NewAsset :admin-user="user" @done="refresh(true)" /></li>
                <li><button type="button" class="s-item" @click="refresh(false)">Refresh</button></li>
              </ul>
            </div>
          </div>
          <div class="assets-scroll">
            <div role="table" aria-labelledby="assets-list" class="assets-table">
              <div role="rowgroup">
                <div role="row" class="assets-grid assets-head">
                  <span role="columnheader" :aria-sort="descending ? 'descending' : 'ascending'" class="flex min-w-0">
                    <button type="button" class="assets-sort" @click="descending = !descending">
                      <span>Asset</span>
                      <svg
                        width="14"
                        height="14"
                        viewBox="0 0 24 24"
                        fill="none"
                        stroke="currentColor"
                        stroke-width="2"
                        stroke-linecap="round"
                        stroke-linejoin="round"
                        aria-hidden="true"
                      >
                        <path :d="descending ? ICONS.newest : ICONS.oldest" />
                      </svg>
                    </button>
                  </span>
                  <span role="columnheader">Networks</span>
                  <span v-for="[label] in CAPABILITIES" :key="label" role="columnheader">{{ label }}</span>
                  <span role="columnheader">Source</span>
                  <span role="columnheader" class="s-end">Price</span>
                  <span aria-hidden="true"></span>
                </div>
              </div>
              <div role="rowgroup">
                <template v-for="row in rows" :key="row.coin.id">
                  <div role="row" class="assets-grid assets-row">
                    <span role="rowheader" class="assets-name">
                      <button
                        type="button"
                        class="assets-go"
                        :aria-expanded="openId === row.coin.id ? 'true' : 'false'"
                        :aria-controls="panelId(row)"
                        @click="openId = openId === row.coin.id ? '' : row.coin.id"
                      >
                        <span class="font-semibold">{{ row.coin.symbol }}</span>
                        <span class="assets-clip s-muted">{{ coinName(row.coin) }}</span>
                      </button>
                    </span>
                    <span role="cell" class="assets-net">
                      <ChainDot v-if="row.single" :chain="row.single.chain" small />
                      <span class="assets-clip" :class="{ 's-muted': !row.lines.length }">{{ row.networks }}</span>
                    </span>
                    <span
                      v-for="cap in row.caps"
                      :key="cap.label"
                      role="cell"
                      class="assets-cap assets-wide"
                      :class="{ 's-muted': !cap.on }"
                    >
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
                      >
                        <path :d="cap.on ? ICONS.check : ICONS.idle" />
                      </svg>
                      <span>{{ cap.word }}</span><span class="sr-only">{{ cap.quiet }}</span>
                    </span>
                    <span role="cell" class="assets-src s-muted">{{ row.source }}</span>
                    <span role="cell" class="assets-price" :class="{ 's-muted': !row.priced }">{{ row.price }}</span>
                    <svg
                      class="assets-wide assets-chevron"
                      width="16"
                      height="16"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="#9AA7B4"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                    >
                      <path :d="openId === row.coin.id ? ICONS.up : ICONS.down" />
                    </svg>
                  </div>
                  <div v-if="openId === row.coin.id" role="row">
                    <div :id="panelId(row)" role="cell" class="assets-panel">
                      <p v-if="!row.lines.length" class="assets-bare s-muted">No networks yet</p>
                      <ul v-else role="list" :aria-label="`${row.coin.symbol} networks`" class="assets-lines">
                        <li v-for="line in row.lines" :key="line.id" class="assets-grid assets-line">
                          <span class="assets-where">
                            <ChainDot :chain="line.chain" small />
                            <a
                              v-if="mayOpenNetwork"
                              :href="`${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(line.networkId)}`"
                              class="assets-link"
                              >{{ line.title }}</a
                            >
                            <span v-else class="assets-link">{{ line.title }}</span>
                            <span v-if="line.pending" class="assets-cap s-muted">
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
                                <path :d="ICONS.clock" />
                              </svg>
                              <span>{{ line.pending }}</span>
                            </span>
                          </span>
                          <span class="flex min-w-0 items-center">
                            <CopyValue
                              v-if="line.contract"
                              :value="line.contract"
                              :shown="line.short"
                              what="contract"
                            />
                            <span v-else class="s-muted">Native coin</span>
                          </span>
                          <span
                            v-for="cap in line.caps"
                            :key="cap.label"
                            class="assets-cap"
                            :class="{ 's-muted': !cap.on }"
                          >
                            <span class="assets-lab" aria-hidden="true">{{ cap.label }}</span>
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
                            >
                              <path :d="cap.on ? ICONS.check : ICONS.idle" />
                            </svg>
                            <span
                              ><span class="sr-only">{{ cap.label }}: </span>{{ cap.word }}</span
                            ><span class="sr-only">{{ cap.quiet }}</span>
                          </span>
                          <span class="s-muted whitespace-nowrap">{{ line.standard }}</span>
                          <span class="assets-dec s-muted">{{ line.decimals }}</span>
                          <span class="assets-wide" aria-hidden="true"></span>
                        </li>
                      </ul>
                    </div>
                  </div>
                </template>
              </div>
            </div>
          </div>
          <div v-if="!rows.length" class="assets-empty">
            <p role="status" class="m-0 font-semibold">No assets match</p>
            <button type="button" class="s-btn" @click="clearFilters">Clear filters</button>
          </div>
          <p v-else role="status" class="assets-foot">{{ assetsText(rows) }}</p>
        </section>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import AddToken from "../components/AddToken.vue";
import ChainDot from "../components/ChainDot.vue";
import CopyValue from "../components/CopyValue.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import NewAsset from "../components/NewAsset.vue";
import PageHeader from "../components/PageHeader.vue";
import Segmented from "../components/Segmented.vue";
import { can } from "../shared/can";
import {
  CAPABILITIES,
  assetRows,
  assetsText,
  type AssetQuery,
  type AssetRow,
  type DeploymentsResponse,
} from "../lib/coinDeployments";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { coinName, countingSources, currentPrice, priceText, type Rate, type SourcesResponse } from "../shared/rates";
import { consoleGet } from "../shared/api";

const ICONS = {
  failed: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6",
  warning: "M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2",
  search: "M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM20 20l-3.8-3.8",
  more: "M5 12h.01M12 12h.01M19 12h.01",
  check: "M5 12.5l4.5 4.5L19 7.5",
  idle: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM8 12h8",
  clock: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM12 7.5V12l3 2",
  down: "M6 9.5l6 6 6-6",
  up: "M6 14.5l6-6 6 6",
  newest: "M12 5v14M6 13l6 6 6-6",
  oldest: "M12 19V5M6 11l6-6 6 6",
};
const PRICING = [
  { id: "all", label: "All" },
  { id: "priced", label: "Priced" },
  { id: "off", label: "No price" },
];

// A routed page gets no adminUser prop; these only decide rendering, the routes enforce the keys.
const core = useCoreStore();
const user = computed(() => core.adminUser);
const mayRead = computed(() => can(user.value, "coins:list"));
const mayPrices = computed(() => can(user.value, "custom:reference.read"));
const mayOpenNetwork = computed(() => can(user.value, "blockchains:show"));
const mayAddToken = computed(() => can(user.value, "custom:blockchains.configure") && mayPrices.value);

const state = ref<"loading" | "error" | "ready">("loading");
const catalog = ref<DeploymentsResponse>({ coins: [], deployments: [] });
const rates = ref<Rate[]>([]);
const sources = ref<SourcesResponse | null>(null);
const pricesFailed = ref(false);
const now = ref(Date.now());

const search = ref("");
const pricing = ref<AssetQuery["pricing"]>("all");
const descending = ref(false);
const openId = ref("");
const moreOpen = ref(false);
const moreButton = ref<HTMLButtonElement | null>(null);
const moreList = ref<HTMLElement | null>(null);

const prices = computed(
  () =>
    new Map(
      catalog.value.coins.map((coin) => {
        const price = currentPrice(
          rates.value.find((rate) => rate.coin_code === coin.code),
          now.value,
        );
        return [coin.code, price === null ? null : priceText(price)];
      }),
    ),
);
const counts = computed(() =>
  sources.value === null
    ? null
    : new Map(
        catalog.value.coins.map((coin) => [coin.code, countingSources(sources.value!.sources, coin.code, now.value)]),
      ),
);
const rows = computed<AssetRow[]>(() =>
  assetRows(catalog.value, prices.value, counts.value, {
    search: search.value,
    pricing: pricing.value,
    descending: descending.value,
  }),
);
const panelId = (row: AssetRow) => `asset-${row.coin.id}`;

function clearFilters() {
  search.value = "";
  pricing.value = "all";
  openId.value = "";
}

// The dialog takes focus from the More button, so it returns there when the dialog closes.
function chose(event: MouseEvent) {
  if (!(event.target as HTMLElement).closest("button")) return;
  moreButton.value?.focus();
  moreList.value?.hidePopover();
}

const read = <T,>(path: string) => consoleGet<T>(`/${path}`);

// Signals and doors can overlap reads: only the newest one asked for lands.
let pricesAsked = 0;
let listAsked = 0;

// Prices are a part: when they fail the list stays, priced as unknown, and says so.
async function readPrices() {
  if (!mayPrices.value) return;
  const asked = ++pricesAsked;
  try {
    const [answer, sourceAnswer] = await Promise.all([
      read<{ data?: Rate[] }>("rates"),
      read<SourcesResponse>("rates/sources"),
    ]);
    if (!Array.isArray(answer.data) || !Array.isArray(sourceAnswer.sources)) throw new Error("prices");
    if (asked !== pricesAsked) return;
    rates.value = answer.data;
    sources.value = sourceAnswer;
    pricesFailed.value = false;
  } catch {
    if (asked === pricesAsked) pricesFailed.value = true;
  } finally {
    now.value = Date.now();
  }
}

// quiet: a signal or a door's answer, which keeps the last good list when the read fails.
async function refresh(quiet: boolean) {
  if (!mayRead.value) return;
  const asked = ++listAsked;
  try {
    const answer = await read<DeploymentsResponse>("deployments");
    if (!Array.isArray(answer.coins) || !Array.isArray(answer.deployments)) throw new Error("assets");
    if (asked !== listAsked) return;
    catalog.value = answer;
  } catch {
    if (asked === listAsked && (!quiet || state.value !== "ready")) state.value = "error";
    return;
  }
  await readPrices();
  if (asked === listAsked) state.value = "ready";
}

async function load() {
  state.value = "loading";
  await refresh(false);
}

// A price that expires while the page is open stops showing.
let clock: ReturnType<typeof setInterval> | undefined;
onMounted(() => {
  void load();
  clock = setInterval(() => {
    now.value = Date.now();
  }, 30_000);
});
onBeforeUnmount(() => clearInterval(clock));
</script>

<style scoped>
.assets-state {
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
.assets-error {
  flex: 1 1 260px;
  min-width: 0;
  margin: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  font-weight: 600;
}
.assets-error svg {
  flex: none;
}
.assets-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  padding: 12px 16px;
}
.assets-search {
  position: relative;
  flex: 1 1 240px;
  min-width: 0;
  max-width: 360px;
}
.assets-search svg {
  position: absolute;
  left: 12px;
  top: 14px;
  color: #9aa7b4;
}
.assets-search .s-field {
  padding-left: 36px;
}
.assets-search .s-field::placeholder {
  color: #9aa7b4;
  opacity: 1;
}
.assets-more {
  flex: none;
  margin-left: auto;
  anchor-name: --assets-more;
}
.assets-more:hover {
  color: #e9eef4;
}
.assets-more-list {
  position-anchor: --assets-more;
  position-area: block-end span-inline-start;
  position-try-fallbacks: flip-block;
  inset: auto;
  margin: 4px 0 0;
  min-width: 184px;
}
@supports not (anchor-name: --a) {
  .assets-more-list {
    inset: auto 16px auto auto;
  }
}

.assets-scroll {
  position: relative;
  overflow-x: auto;
}
.assets-table {
  min-width: 960px;
}
.assets-grid {
  display: grid;
  align-items: center;
  gap: 16px;
  grid-template-columns:
    minmax(0, 1.5fr) minmax(0, 1.2fr) minmax(0, 0.8fr) minmax(0, 0.8fr) minmax(0, 0.8fr) minmax(0, 0.9fr)
    minmax(0, 1fr) 16px;
}
.assets-head {
  padding: 0 16px;
  border-top: 1px solid #212b35;
  color: #9aa7b4;
}
.assets-sort {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #9aa7b4;
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.assets-sort:hover {
  color: #e9eef4;
}
.assets-sort:focus-visible {
  outline-offset: -2px;
}
.assets-row {
  position: relative;
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.assets-row:hover {
  background: #1c242d;
}
.assets-name {
  display: flex;
  min-width: 0;
}
/* The row's name is its button; the click area is the whole row. */
.assets-go {
  display: inline-flex;
  align-items: center;
  gap: 8px;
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
.assets-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.assets-clip {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.assets-net {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
.assets-cap {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.assets-cap svg {
  flex: none;
}
.assets-src {
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.assets-price {
  text-align: right;
  font-weight: 600;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.assets-chevron {
  justify-self: end;
}
.assets-panel {
  padding-bottom: 8px;
}
.assets-bare {
  margin: 0;
  padding: 4px 16px 12px;
}
.assets-lines {
  list-style: none;
  margin: 0;
  padding: 0;
}
.assets-line {
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
}
.assets-where {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0 10px;
  min-width: 0;
  padding-left: 12px;
}
.assets-link {
  display: inline-flex;
  align-items: center;
  min-height: 44px;
  color: #e9eef4;
  font-weight: 500;
  text-decoration: none;
  white-space: nowrap;
}
a.assets-link:hover {
  text-decoration: underline;
}
.assets-dec {
  text-align: right;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.assets-lab {
  display: none;
}
.assets-empty {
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
.assets-foot {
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
  /* Rows take two lines: the asset and its price, then its networks and sources; the head and the three per-network columns go. */
  .assets-table {
    min-width: 0;
  }
  .assets-head,
  .assets-wide {
    display: none;
  }
  .assets-row.assets-grid {
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 0 12px;
    padding: 4px 16px 12px;
  }
  .assets-name {
    grid-area: 1 / 1;
  }
  .assets-net {
    grid-area: 2 / 1;
  }
  .assets-price {
    grid-area: 1 / 2;
  }
  .assets-src {
    grid-area: 2 / 2;
    justify-self: end;
  }
  /* A network's line: its name on a line of its own, then labelled values two by two. */
  .assets-line.assets-grid {
    grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
    gap: 0 12px;
    padding: 4px 16px 12px;
  }
  .assets-line > span {
    min-height: 32px;
  }
  .assets-where {
    grid-column: 1 / -1;
    padding-left: 0;
  }
  .assets-dec {
    text-align: left;
  }
  .assets-lab {
    display: inline;
    color: #9aa7b4;
  }
}
</style>
