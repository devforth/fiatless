<template>
  <section class="wallet-catalogue p-6 text-consoleText" :aria-busy="loading">
    <LiveUpdates :topics="deposit ? ['customers'] : ['balances', 'prices']" @change="live" />
    <PageHeader :title="deposit ? 'Customers' : 'Wallets'" :subtitle="summary" />
    <p v-if="!mayRead" class="text-sm text-consoleTextDim">Ask an administrator for access.</p>

    <template v-else>
      <div class="mb-3 flex flex-wrap items-center gap-2">
        <template v-if="mayFilter">
          <input v-model="search" type="search" class="control search" :aria-label="deposit ? 'Find a customer or address' : 'Find an address or asset'" :placeholder="deposit ? 'Customer or address…' : 'Address or asset…'" />
          <select v-model="chain" class="control" aria-label="Network"><option value="">All networks</option><option v-for="item in chains" :key="item.id" :value="item.id">{{ item.name }} {{ item.network?.toLowerCase() }}</option></select>
          <select v-if="deposit" v-model="status" class="control" aria-label="Status"><option value="">All statuses</option><option v-for="(item, key) in CUSTOMER_STATUS" :key="key" :value="key">{{ item.label }}</option></select>
          <button v-if="search || chain || status" class="text-[13px] text-consoleLink underline" type="button" @click="clearFilters">Clear</button>
        </template>
        <button type="button" class="control ml-auto" :disabled="loading" @click="refresh">Refresh</button>
      </div>
      <p v-if="error" role="alert" class="mb-3 rounded border border-pillNegativeEdge bg-pillNegativeFill p-3 text-sm text-consoleNegative">{{ error }}</p>

      <div class="overflow-x-auto rounded-md border border-consoleLineStrong bg-consoleSurface">
        <table class="w-full text-left text-[13px]">
          <caption class="sr-only">{{ deposit ? 'Customers' : 'Wallets' }}</caption>
          <thead class="bg-consoleRaised text-xs uppercase tracking-wide text-consoleTextDim">
            <tr>
              <th v-if="deposit" scope="col" :aria-sort="sortState('customer')"><button type="button" @click="setSort('customer')">Customer <span aria-hidden="true">{{ sortArrow('customer') }}</span></button></th>
              <th scope="col" :aria-sort="sortState('chain')"><button type="button" @click="setSort('chain')">Network <span aria-hidden="true">{{ sortArrow('chain') }}</span></button></th>
              <th v-if="deposit && addressVisible" scope="col">Deposit address</th>
              <th v-if="!deposit" scope="col" :aria-sort="sortState('address')"><button type="button" @click="setSort('address')">Address <span aria-hidden="true">{{ sortArrow('address') }}</span></button></th>
              <th v-if="deposit" scope="col">Status</th>
              <template v-if="!deposit && balancesVisible">
                <th scope="col">Assets</th>
                <th scope="col" class="text-right">Value</th>
                <th scope="col" :aria-sort="sortState('activity')"><button type="button" @click="setSort('activity')">Last activity <span aria-hidden="true">{{ sortArrow('activity') }}</span></button></th>
              </template>
              <th v-if="deposit" scope="col" :aria-sort="sortState('created')"><button type="button" @click="setSort('created')">Created <span aria-hidden="true">{{ sortArrow('created') }}</span></button></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in shownRows" :key="row.id">
              <td v-if="deposit"><a v-if="mayShow" :href="detailHref(row.id)" class="text-consoleLink">{{ row.external_id }}</a><span v-else>{{ row.external_id }}</span></td>
              <td class="whitespace-nowrap"><span class="inline-flex items-center gap-2"><img v-if="chainLogoSrc(row.logo_url)" :src="chainLogoSrc(row.logo_url)" alt="" class="h-4 w-4 object-contain" /><span :class="chainHue(row.family_name)">{{ row.chain_name }}</span><span class="text-consoleTextDim">{{ row.network?.toLowerCase() }}</span></span></td>
              <td v-if="deposit && addressVisible" class="whitespace-nowrap">
                <span v-if="row.address" :title="row.address" class="console-figure">{{ shortAddress(row.address) }}</span><span v-else class="text-consoleTextDim">—</span>
                <span v-if="row.routing_tag != null" class="ml-2 console-figure text-xs text-consoleTextDim">tag {{ row.routing_tag }}</span>
              </td>
              <td v-if="!deposit" class="whitespace-nowrap">
                <a v-if="mayShow" :href="detailHref(row.id)" :title="row.address || row.id" class="console-figure text-consoleLink">{{ row.address ? shortAddress(row.address) : row.id.slice(0, 8) }}</a>
                <span v-else :title="row.address || row.id" class="console-figure">{{ row.address ? shortAddress(row.address) : row.id.slice(0, 8) }}</span>
              </td>
              <td v-if="deposit" class="whitespace-nowrap">
                <span class="status-pill" :class="`status-${CUSTOMER_STATUS[row.state].tone}`">{{ CUSTOMER_STATUS[row.state].label }}</span>
                <InfoTip v-if="row.reason" :text="row.reason" />
              </td>
              <template v-if="!deposit && balancesVisible">
                <td><div class="flex flex-wrap items-center gap-2"><span v-for="asset in row.balances" :key="asset.chain_asset_id || asset.asset_key" class="inline-flex items-center gap-1.5 whitespace-nowrap"><img v-if="chainLogoSrc(asset.logo_url)" :src="chainLogoSrc(asset.logo_url)" alt="" class="h-4 w-4 object-contain" />{{ asset.symbol }}</span><span v-if="!row.balances.length" class="text-consoleTextDim">—</span></div></td>
                <td class="whitespace-nowrap text-right">
                  <span v-if="row.valuation.rows.some((asset) => asset.usd !== null)" class="console-figure" :title="row.valuation.total">{{ money(row.valuation.total) }} USD</span>
                  <span v-else class="text-consoleTextDim">{{ row.balances.length ? 'Unknown' : '—' }}</span>
                  <InfoTip v-if="row.caveat" :text="row.caveat" />
                </td>
                <td class="whitespace-nowrap console-figure text-xs text-consoleTextDim">{{ date(row.last_activity_at) || '—' }}</td>
              </template>
              <td v-if="deposit" class="whitespace-nowrap console-figure text-xs text-consoleTextDim">{{ date(row.created_at) || '—' }}</td>
            </tr>
            <tr v-if="!shownRows.length"><td :colspan="6" class="py-8 text-center text-consoleTextDim">{{ loading ? 'Loading…' : error ? '' : deposit ? 'No customers found.' : 'No wallets found.' }}</td></tr>
          </tbody>
        </table>
      </div>
      <footer v-if="total > rows.length" class="mt-3 flex items-center justify-end gap-2 text-xs text-consoleTextDim">
        <span class="console-figure">{{ (page - 1) * limit + 1 }}–{{ Math.min(page * limit, total) }} of {{ total }}</span>
        <button type="button" class="control" aria-label="Previous page" :disabled="loading || page <= 1" @click="goPage(page - 1)">‹</button>
        <button type="button" class="control" aria-label="Next page" :disabled="loading || page >= pages" @click="goPage(page + 1)">›</button>
      </footer>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import PageHeader from "./PageHeader.vue";
import InfoTip from "./InfoTip.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { can } from "./can";
import { chainLogoSrc } from "./chainLogo";
import { chainHue } from "./chainHue";
import { shortAddress } from "./addressDisplay";
import { formatConsoleDateTime as date } from "./consoleDate";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatAssetAmount } from "./exactDecimal";
import { valuationCaveat, valueWallet, type AssetBalance } from "./walletValuation";
import { CUSTOMER_STATUS, customerStatus, failureReason, type CustomerStatus } from "./walletListState";
import type { Rate } from "./rates";

const props = defineProps<{ adminUser?: unknown; deposit?: boolean }>();
const core = useCoreStore();
const adminUser = computed(() => props.adminUser ?? core.adminUser);
type Row = { id: string; blockchain_id: string; chain_name: string; network: string; family_name: string; logo_url: string | null; address: string | null; external_id?: string; routing_tag?: string | null; status: string; history_sync_status: string | null; history_sync_failure_message?: string | null; failure_message?: string | null; created_at: string; last_activity_at?: string | null; balances: AssetBalance[] };
const route = useRoute();
const router = useRouter();
const resource = props.deposit ? "deposit_wallets" : "wallets";
const mayRead = computed(() => can(adminUser.value, `${resource}:list`));
const mayShow = computed(() => can(adminUser.value, `${resource}:show`));
const mayFilter = computed(() => can(adminUser.value, `${resource}:filter`));
const rows = ref<Row[]>([]);
const chains = ref<{ id: string; name: string; network: string }[]>([]);
const chain = ref(String(route.query.chain || ''));
const search = ref(String(route.query.search || ''));
const status = ref(Object.hasOwn(CUSTOMER_STATUS, String(route.query.status)) ? String(route.query.status) : '');
const sort = ref(String(route.query.sort || (props.deposit ? 'created' : 'chain')));
const direction = ref(route.query.direction === 'asc' || route.query.direction === 'desc' ? route.query.direction : props.deposit ? 'desc' : 'asc');
const limit = [25, 50, 100].includes(Number(route.query.limit)) ? Number(route.query.limit) : 25;
const page = ref(Math.max(1, Number(route.query.page) || 1));
const total = ref(0), chainCount = ref(0), customers = ref(0);
const addressVisible = ref(false), loading = ref(false), loaded = ref(false), error = ref('');
const balancesVisible = ref(false);
const rates = ref<Rate[] | null>(null);
const now = ref(Date.now());
const pages = computed(() => Math.max(1, Math.ceil(total.value / limit)));
const plural = (count: number, noun: string) => `${count} ${noun}${count === 1 ? '' : 's'}`;
const summary = computed(() => loaded.value && mayRead.value ? `${props.deposit ? plural(customers.value, 'customer') : plural(total.value, 'wallet')} · ${plural(chainCount.value, 'network')}` : undefined);
const shownRows = computed(() => rows.value.map((row) => {
  const balances = row.balances ?? [];
  const valuation = valueWallet(balances, rates.value, now.value);
  const state: CustomerStatus = customerStatus(row);
  return { ...row, balances, valuation, state, reason: state === 'failed' ? failureReason(row) : '', caveat: valuationCaveat(valuation, row.history_sync_status) };
}));
const money = (value: string) => { const amount = formatAssetAmount(value, 2); if (amount.text.includes('<') || amount.text === '-') return amount.text; const [whole, decimal = ''] = amount.text.split('.'); return `${whole}.${decimal.padEnd(2, '0')}`; };
const detailHref = (id: string) => `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(id)}`;
const sortState = (name: string): 'ascending' | 'descending' | 'none' => sort.value === name ? direction.value === 'asc' ? 'ascending' : 'descending' : 'none';
const sortArrow = (name: string) => sort.value === name ? direction.value === 'asc' ? '↑' : '↓' : '↕';
function setSort(name: string) { direction.value = sort.value === name && direction.value === 'asc' ? 'desc' : 'asc'; sort.value = name; reload(); }
function goPage(value: number) { page.value = Math.max(1, Math.min(pages.value, Math.floor(value) || 1)); void load(); }
function reload() { page.value = 1; void load(); }
function refresh() { void load(); void loadRates(); }
// A change elsewhere: once no read is in flight, re-read the same page and filters quietly; a failed read keeps the rows.
function live() {
  if (reading) { again = true; return; }
  void load(true);
  void loadRates();
}
function clearFilters() { search.value = ''; chain.value = ''; status.value = ''; }

let request = 0, reading = 0, again = false;
async function load(quiet = false) {
  if (!mayRead.value) return;
  const current = ++request;
  reading++;
  if (!quiet) {
    loading.value = true;
    error.value = '';
  }
  const query = new URLSearchParams({ page: String(page.value), limit: String(limit), sort: sort.value, direction: direction.value });
  if (chain.value) query.set('chain', chain.value);
  if (search.value.trim()) query.set('search', search.value.trim());
  if (status.value) query.set('status', status.value);
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/${props.deposit ? 'deposit-wallets' : 'wallets'}/list?${query}`, { cache: 'no-store' });
    const body = await response.json();
    if (!response.ok) throw new Error(body.error || 'Could not load the list.');
    if (current !== request) return;
    rows.value = body.rows;
    chains.value = body.chains;
    total.value = Number(body.total);
    chainCount.value = Number(body.chain_count);
    customers.value = Number(body.customers || 0);
    page.value = body.page;
    addressVisible.value = body.address_visible === true;
    balancesVisible.value = body.balances_visible === true;
    loaded.value = true;
    error.value = '';
    await router.replace({ query: Object.fromEntries(query) });
  } catch (cause) { if (current === request && !quiet) error.value = cause instanceof Error ? cause.message : 'Could not load the list.'; }
  finally {
    if (current === request) loading.value = false;
    if (--reading === 0 && again) { again = false; live(); }
  }
}
// A failed read keeps the last rates: each carries its own expiry, which the clock enforces.
async function loadRates() {
  if (props.deposit || !can(adminUser.value, 'custom:reference.read')) return;
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/rates`, { cache: 'no-store' });
    const body = await response.json();
    if (response.ok && body.quote_currency === 'USD' && Array.isArray(body.data)) rates.value = body.data;
  } catch { /* the last rates stand */ }
  now.value = Date.now();
}
let debounce: ReturnType<typeof setTimeout>;
let clock: ReturnType<typeof setInterval>;
watch([search, chain, status], () => { clearTimeout(debounce); debounce = setTimeout(reload, 250); });
watch(mayRead, (allowed) => { if (allowed) refresh(); });
onMounted(() => { void load(); void loadRates(); clock = setInterval(() => { now.value = Date.now(); }, 10000); });
onBeforeUnmount(() => { ++request; again = false; clearTimeout(debounce); clearInterval(clock); });
</script>

<style scoped>
.control { @apply border border-consoleLineStrong bg-consoleSurface; min-height: 32px; border-radius: 4px; padding: 4px 10px; font-size: 13px; color: inherit; }
.control:disabled { opacity: .45; cursor: default; }
.control:focus-visible, a:focus-visible, th button:focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 2px; }
.control.search { @apply bg-consolePage border-consoleFieldEdge; width: 260px; }
th { @apply border-b border-consoleLineStrong; height: 34px; padding: 0 12px; white-space: nowrap; font-weight: 600; }
th button { min-height: 34px; display: flex; align-items: center; gap: 6px; width: 100%; text-align: left; font: inherit; text-transform: inherit; letter-spacing: inherit; }
td { @apply border-b border-consoleLine; height: 39px; padding: 8px 12px; vertical-align: middle; }
tr:last-child td { border-bottom: 0; }
tbody tr:hover { @apply bg-consoleRaised; }
.status-pill { display: inline-block; border: 1px solid; border-radius: 999px; padding: 1px 7px; font-size: 12px; white-space: nowrap; }
.status-positive { @apply text-pillPositiveText bg-pillPositiveFill border-pillPositiveEdge; }
.status-negative { @apply text-pillNegativeText bg-pillNegativeFill border-pillNegativeEdge; }
.status-warning { @apply text-pillWarningText bg-pillWarningFill border-pillWarningEdge; }
@media (max-width: 720px) { .wallet-catalogue { padding: 16px; } .control.search { width: 200px; } }
</style>
