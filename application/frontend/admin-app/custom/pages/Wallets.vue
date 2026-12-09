<template>
  <section class="wallet-catalogue p-6 text-consoleText" :aria-busy="loading">
    <LiveUpdates :topics="['balances', 'prices']" @change="live" />
    <PageHeader title="Wallets" :subtitle="summary" />
    <p v-if="!mayRead" class="text-sm text-consoleTextDim">Ask an administrator for access.</p>

    <template v-else>
      <div class="mb-3 flex flex-wrap items-center gap-2">
        <template v-if="mayFilter">
          <input
            v-model="search"
            type="search"
            class="control search"
            aria-label="Find an address or asset"
            placeholder="Address or asset…"
          />
          <select v-model="chain" class="control" aria-label="Network">
            <option value="">All networks</option>
            <option v-for="item in chains" :key="item.id" :value="item.id">
              {{ item.name }} {{ item.network?.toLowerCase() }}
            </option>
          </select>
          <button
            v-if="search || chain"
            class="text-[13px] text-consoleLink underline"
            type="button"
            @click="clearFilters"
          >
            Clear
          </button>
        </template>
        <button type="button" class="control ml-auto" :disabled="loading" @click="refresh">Refresh</button>
      </div>
      <p
        v-if="error"
        role="alert"
        class="mb-3 rounded border border-pillNegativeEdge bg-pillNegativeFill p-3 text-sm text-consoleNegative"
      >
        {{ error }}
      </p>

      <div class="overflow-x-auto rounded-md border border-consoleLineStrong bg-consoleSurface">
        <table class="w-full text-left text-[13px]">
          <caption class="sr-only">
            Wallets
          </caption>
          <thead class="bg-consoleRaised text-xs uppercase tracking-wide text-consoleTextDim">
            <tr>
              <th scope="col" :aria-sort="sortState('chain')">
                <button type="button" @click="setSort('chain')">
                  Network <span aria-hidden="true">{{ sortArrow("chain") }}</span>
                </button>
              </th>
              <th scope="col" :aria-sort="sortState('address')">
                <button type="button" @click="setSort('address')">
                  Address <span aria-hidden="true">{{ sortArrow("address") }}</span>
                </button>
              </th>
              <template v-if="balancesVisible">
                <th scope="col">Assets</th>
                <th scope="col" class="text-right">Value</th>
                <th scope="col" :aria-sort="sortState('activity')">
                  <button type="button" @click="setSort('activity')">
                    Last activity <span aria-hidden="true">{{ sortArrow("activity") }}</span>
                  </button>
                </th>
              </template>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in shownRows" :key="row.id">
              <td class="whitespace-nowrap">
                <span class="inline-flex items-center gap-2"
                  ><img
                    v-if="chainLogoSrc(row.logo_url)"
                    :src="chainLogoSrc(row.logo_url)"
                    alt=""
                    class="h-4 w-4 object-contain"
                  /><span :class="chainHue(row.family_name)">{{ row.chain_name }}</span
                  ><span class="text-consoleTextDim">{{ row.network?.toLowerCase() }}</span></span
                >
              </td>
              <td class="whitespace-nowrap">
                <a
                  v-if="mayShow"
                  :href="detailHref(row.id)"
                  :title="row.address || row.id"
                  class="console-figure text-consoleLink"
                  >{{ row.address ? shortAddress(row.address) : row.id.slice(0, 8) }}</a
                >
                <span v-else :title="row.address || row.id" class="console-figure">{{
                  row.address ? shortAddress(row.address) : row.id.slice(0, 8)
                }}</span>
              </td>
              <template v-if="balancesVisible">
                <td>
                  <div class="flex flex-wrap items-center gap-2">
                    <span
                      v-for="asset in row.balances"
                      :key="asset.chain_asset_id || asset.asset_key"
                      class="inline-flex items-center gap-1.5 whitespace-nowrap"
                      ><img
                        v-if="chainLogoSrc(asset.logo_url)"
                        :src="chainLogoSrc(asset.logo_url)"
                        alt=""
                        class="h-4 w-4 object-contain"
                      />{{ asset.symbol }}</span
                    ><span v-if="!row.balances.length" class="text-consoleTextDim">—</span>
                  </div>
                </td>
                <td class="whitespace-nowrap text-right">
                  <span
                    v-if="row.valuation.rows.some((asset) => asset.usd !== null)"
                    class="console-figure"
                    :title="row.valuation.total"
                    >{{ money(row.valuation.total) }} USD</span
                  >
                  <span v-else class="text-consoleTextDim">{{ row.balances.length ? "Unknown" : "—" }}</span>
                  <InfoTip v-if="row.caveat" :text="row.caveat" />
                </td>
                <td class="whitespace-nowrap console-figure text-xs text-consoleTextDim">
                  {{ date(row.last_activity_at) || "—" }}
                </td>
              </template>
            </tr>
            <tr v-if="!shownRows.length">
              <td :colspan="5" class="py-8 text-center text-consoleTextDim">
                {{ loading ? "Loading…" : error ? "" : "No wallets found." }}
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <footer v-if="total > rows.length" class="mt-3 flex items-center justify-end gap-2 text-xs text-consoleTextDim">
        <span class="console-figure"
          >{{ (page - 1) * limit + 1 }}–{{ Math.min(page * limit, total) }} of {{ total }}</span
        >
        <button
          type="button"
          class="control"
          aria-label="Previous page"
          :disabled="loading || page <= 1"
          @click="goPage(page - 1)"
        >
          ‹
        </button>
        <button
          type="button"
          class="control"
          aria-label="Next page"
          :disabled="loading || page >= pages"
          @click="goPage(page + 1)"
        >
          ›
        </button>
      </footer>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import PageHeader from "../components/PageHeader.vue";
import InfoTip from "../components/InfoTip.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import { can } from "../shared/can";
import { chainLogoSrc } from "../shared/chainLogo";
import { chainHue } from "../shared/chainHue";
import { shortAddress } from "../shared/addressDisplay";
import { formatConsoleDateTime as date } from "../shared/consoleDate";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { consoleGet, consoleReply } from "../shared/api";
import { formatAssetAmount } from "../shared/exactDecimal";
import { valuationCaveat, valueWallet, type AssetBalance } from "../lib/walletValuation";
import type { Rate } from "../shared/rates";

const props = defineProps<{ adminUser?: unknown }>();
const core = useCoreStore();
const adminUser = computed(() => props.adminUser ?? core.adminUser);
type Row = {
  id: string;
  blockchain_id: string;
  chain_name: string;
  network: string;
  family_name: string;
  logo_url: string | null;
  address: string | null;
  history_sync_status: string | null;
  last_activity_at?: string | null;
  balances: AssetBalance[];
};
const route = useRoute();
const router = useRouter();
const mayRead = computed(() => can(adminUser.value, "wallets:list"));
const mayShow = computed(() => can(adminUser.value, "wallets:show"));
const mayFilter = computed(() => can(adminUser.value, "wallets:filter"));
const rows = ref<Row[]>([]);
const chains = ref<{ id: string; name: string; network: string }[]>([]);
const chain = ref(String(route.query.chain || ""));
const search = ref(String(route.query.search || ""));
const sort = ref(String(route.query.sort || "chain"));
const direction = ref(
  route.query.direction === "asc" || route.query.direction === "desc" ? route.query.direction : "asc",
);
const limit = [25, 50, 100].includes(Number(route.query.limit)) ? Number(route.query.limit) : 25;
const page = ref(Math.max(1, Number(route.query.page) || 1));
const total = ref(0),
  chainCount = ref(0);
const loading = ref(false),
  loaded = ref(false),
  error = ref("");
const balancesVisible = ref(false);
const rates = ref<Rate[] | null>(null);
const now = ref(Date.now());
const pages = computed(() => Math.max(1, Math.ceil(total.value / limit)));
const plural = (count: number, noun: string) => `${count} ${noun}${count === 1 ? "" : "s"}`;
const summary = computed(() =>
  loaded.value && mayRead.value
    ? `${plural(total.value, "wallet")} · ${plural(chainCount.value, "network")}`
    : undefined,
);
const shownRows = computed(() =>
  rows.value.map((row) => {
    const balances = row.balances ?? [];
    const valuation = valueWallet(balances, rates.value, now.value);
    return { ...row, balances, valuation, caveat: valuationCaveat(valuation, row.history_sync_status) };
  }),
);
const money = (value: string) => {
  const amount = formatAssetAmount(value, 2);
  if (amount.text.includes("<") || amount.text === "-") return amount.text;
  const [whole, decimal = ""] = amount.text.split(".");
  return `${whole}.${decimal.padEnd(2, "0")}`;
};
const detailHref = (id: string) => `${CONSOLE_BASE_URL}/resource/wallets/show/${encodeURIComponent(id)}`;
const sortState = (name: string): "ascending" | "descending" | "none" =>
  sort.value === name ? (direction.value === "asc" ? "ascending" : "descending") : "none";
const sortArrow = (name: string) => (sort.value === name ? (direction.value === "asc" ? "↑" : "↓") : "↕");
function setSort(name: string) {
  direction.value = sort.value === name && direction.value === "asc" ? "desc" : "asc";
  sort.value = name;
  reload();
}
function goPage(value: number) {
  page.value = Math.max(1, Math.min(pages.value, Math.floor(value) || 1));
  void load();
}
function reload() {
  page.value = 1;
  void load();
}
function refresh() {
  void load();
  void loadRates();
}
// A change elsewhere: once no read is in flight, re-read the same page and filters quietly; a failed read keeps the rows.
function live() {
  if (reading) {
    again = true;
    return;
  }
  void load(true);
  void loadRates();
}
function clearFilters() {
  search.value = "";
  chain.value = "";
}

let request = 0,
  reading = 0,
  again = false;
async function load(quiet = false) {
  if (!mayRead.value) return;
  const current = ++request;
  reading++;
  if (!quiet) {
    loading.value = true;
    error.value = "";
  }
  const query = new URLSearchParams({
    page: String(page.value),
    limit: String(limit),
    sort: sort.value,
    direction: direction.value,
  });
  if (chain.value) query.set("chain", chain.value);
  if (search.value.trim()) query.set("search", search.value.trim());
  try {
    const body = await consoleGet<any>(`/wallets/list?${query}`);
    if (current !== request) return;
    rows.value = body.rows;
    chains.value = body.chains;
    total.value = Number(body.total);
    chainCount.value = Number(body.chain_count);
    page.value = body.page;
    balancesVisible.value = body.balances_visible === true;
    loaded.value = true;
    error.value = "";
    await router.replace({ query: Object.fromEntries(query) });
  } catch (cause) {
    if (current === request && !quiet)
      error.value = cause instanceof Error ? cause.message : "Could not load the list.";
  } finally {
    if (current === request) loading.value = false;
    if (--reading === 0 && again) {
      again = false;
      live();
    }
  }
}
// A failed read keeps the last rates: each carries its own expiry, which the clock enforces.
async function loadRates() {
  if (!can(adminUser.value, "custom:reference.read")) return;
  try {
    const reply = await consoleReply("GET", "/rates");
    const body = reply.body as { quote_currency?: unknown; data?: unknown } | null;
    if (reply.ok && body?.quote_currency === "USD" && Array.isArray(body.data)) rates.value = body.data;
  } catch {
    /* the last rates stand */
  }
  now.value = Date.now();
}
let debounce: ReturnType<typeof setTimeout>;
let clock: ReturnType<typeof setInterval>;
watch([search, chain], () => {
  clearTimeout(debounce);
  debounce = setTimeout(reload, 250);
});
watch(mayRead, (allowed) => {
  if (allowed) refresh();
});
onMounted(() => {
  void load();
  void loadRates();
  clock = setInterval(() => {
    now.value = Date.now();
  }, 10000);
});
onBeforeUnmount(() => {
  ++request;
  again = false;
  clearTimeout(debounce);
  clearInterval(clock);
});
</script>

<style scoped>
.control {
  @apply border border-consoleLineStrong bg-consoleSurface;
  min-height: 32px;
  border-radius: 4px;
  padding: 4px 10px;
  font-size: 13px;
  color: inherit;
}
.control:disabled {
  opacity: 0.45;
  cursor: default;
}
.control:focus-visible,
a:focus-visible,
th button:focus-visible {
  @apply outline-consoleLink;
  outline-style: solid;
  outline-width: 2px;
  outline-offset: 2px;
}
.control.search {
  @apply bg-consolePage border-consoleFieldEdge;
  width: 260px;
}
th {
  @apply border-b border-consoleLineStrong;
  height: 34px;
  padding: 0 12px;
  white-space: nowrap;
  font-weight: 600;
}
th button {
  min-height: 34px;
  display: flex;
  align-items: center;
  gap: 6px;
  width: 100%;
  text-align: left;
  font: inherit;
  text-transform: inherit;
  letter-spacing: inherit;
}
td {
  @apply border-b border-consoleLine;
  height: 39px;
  padding: 8px 12px;
  vertical-align: middle;
}
tr:last-child td {
  border-bottom: 0;
}
tbody tr:hover {
  @apply bg-consoleRaised;
}
@media (max-width: 720px) {
  .wallet-catalogue {
    padding: 16px;
  }
  .control.search {
    width: 200px;
  }
}
</style>
