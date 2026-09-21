<template>
  <section class="wallet-catalogue p-6 text-consoleText" :aria-busy="loading">
    <div class="mb-4 flex flex-wrap items-baseline gap-x-3 gap-y-1">
      <h1 class="text-xl font-semibold tracking-[-0.01em]">{{ deposit ? 'Deposit Wallets' : 'Wallets' }}</h1>
      <p v-if="loaded && mayRead" class="text-[13px] text-consoleTextDim">
        {{ total }} {{ deposit ? 'customer addresses' : 'wallets' }} across {{ chainCount }} {{ chainCount === 1 ? 'chain' : 'chains' }}
        <template v-if="deposit"> · <span class="text-consoleText">{{ accepting }}</span> accepting deposits, {{ syncing }} still syncing history, <span :class="blocked ? 'text-consoleNegative' : ''">{{ blocked }} blocked</span></template>
        <template v-else> · <template v-if="hasValuation"><span class="console-figure text-consoleText" :title="valuedTotal">{{ money(valuedTotal) }} USD</span> valued{{ total > rows.length ? ' on this page' : '' }}</template><span v-else>{{ balancesVisible ? 'USD valuation unavailable' : 'Balances restricted' }}</span><span v-if="balancesVisible && unvalued" class="text-consoleWarning"> · {{ unvalued }} {{ unvalued === 1 ? 'wallet could' : 'wallets could' }} not be fully valued</span><span v-if="provisional" class="text-consoleWarning"> · includes provisional rates</span></template>
      </p>
    </div>

    <div class="mb-3 flex flex-wrap items-center gap-2">
      <button v-if="mayFilter" type="button" class="control inline-flex items-center gap-2" :aria-expanded="filtersOpen" aria-controls="wallet-filters" @click="filtersOpen = !filtersOpen">
        <svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="M2 3h12L9.3 8v5l-2.6-1.5V8z" /></svg>Filters
      </button>
      <button v-if="mayFilter && deposit" type="button" class="control" :class="notAccepting ? 'border-consoleWarning text-consoleWarning' : ''" :aria-pressed="notAccepting" @click="notAccepting = !notAccepting">Not accepting yet{{ loaded ? ` (${syncing + blocked})` : '' }}</button>
      <span class="text-[13px] text-consoleTextDim">{{ search || chain || notAccepting ? 'Filters applied' : `No filters applied${!deposit && loaded && total <= limit ? ` — all ${total} wallets shown on one page` : ''}` }}</span>
      <button v-if="mayFilter && (search || chain || notAccepting)" class="text-[13px] text-consoleLink underline" type="button" @click="clearFilters">Clear</button>
      <form v-if="mayFilter" class="ml-auto flex items-center gap-2" @submit.prevent="reload">
        <label for="wallet-find" class="text-xs uppercase tracking-wide text-consoleTextDim">Find</label>
        <input id="wallet-find" v-model="search" type="search" class="control search" :placeholder="deposit ? 'Customer or address…' : 'Address or asset…'" />
      </form>
      <button type="button" class="control" :class="{ 'ml-auto': !mayFilter }" :disabled="loading" @click="refresh">{{ loading ? 'Reading…' : 'Refresh' }}</button>
    </div>

    <div v-if="mayFilter" v-show="filtersOpen" id="wallet-filters" class="mb-3 flex flex-wrap items-center gap-3 rounded border border-consoleLineStrong bg-consoleSurface p-3 text-[13px]">
      <label class="flex items-center gap-2" for="wallet-chain">Chain
        <select id="wallet-chain" v-model="chain" class="control"><option value="">All chains</option><option v-for="item in chains" :key="item.id" :value="item.id">{{ item.name }} {{ item.network?.toLowerCase() }}</option></select>
      </label>
    </div>
    <p v-if="error" role="alert" class="mb-3 rounded border border-pillNegativeEdge bg-pillNegativeFill p-3 text-sm text-consoleNegative">{{ error }}</p>
    <p v-if="!mayRead" class="text-sm text-consoleTextDim">Your role cannot read this catalogue.</p>

    <template v-else>
      <div class="overflow-x-auto rounded-md border border-consoleLineStrong bg-consoleSurface">
        <table class="w-full text-left text-[13px]">
          <caption class="sr-only">{{ deposit ? 'Customer deposit addresses and their history synchronization' : 'Wallet addresses, assets and USD valuation' }}</caption>
          <thead class="bg-consoleRaised text-xs uppercase tracking-wide text-consoleTextDim">
            <tr>
              <th v-if="deposit" scope="col" :aria-sort="sortState('customer')"><button type="button" @click="setSort('customer')">Customer <span aria-hidden="true">{{ sortArrow('customer') }}</span></button></th>
              <th scope="col" :aria-sort="sortState('chain')"><button type="button" @click="setSort('chain')">Chain <span aria-hidden="true">{{ sortArrow('chain') }}</span></button></th>
              <th scope="col" :aria-sort="deposit ? undefined : sortState('address')"><span v-if="deposit">Deposit address</span><button v-else type="button" @click="setSort('address')">Address <span aria-hidden="true">{{ sortArrow('address') }}</span></button></th>
              <th scope="col">{{ deposit ? 'Address type' : 'Assets held' }}</th>
              <th scope="col" :class="deposit ? '' : 'text-right'">{{ deposit ? 'Accepting deposits' : 'Valued in USD' }}</th>
              <th v-if="!deposit" scope="col" :aria-sort="sortState('activity')"><button type="button" @click="setSort('activity')">Last activity <span aria-hidden="true">{{ sortArrow('activity') }}</span></button></th>
              <th scope="col" :aria-sort="sortState('created')"><button type="button" @click="setSort('created')">Created <span aria-hidden="true">{{ sortArrow('created') }}</span></button></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in shownRows" :key="row.id">
              <td v-if="deposit"><a v-if="mayShow" :href="detailHref(row.id)" class="text-consoleLink">{{ row.external_id }}</a><span v-else>{{ row.external_id }}</span></td>
              <td class="whitespace-nowrap"><span class="inline-flex items-center gap-2"><img v-if="chainLogoSrc(row.logo_url)" :src="chainLogoSrc(row.logo_url)" alt="" class="h-4 w-4 object-contain" /><span :class="chainHue(row.family_name)">{{ row.chain_name }}</span><span class="text-consoleTextDim">{{ row.network?.toLowerCase() }}</span></span></td>
              <td class="whitespace-nowrap">
                <a v-if="row.address && mayShow" :href="detailHref(row.id)" :title="row.address" class="console-figure text-consoleLink">{{ shortAddress(row.address) }}</a>
                <span v-else-if="row.address" :title="row.address" class="console-figure">{{ shortAddress(row.address) }}</span>
                <a v-else-if="mayShow" :href="detailHref(row.id)" class="text-consoleLink">{{ addressVisible ? 'Not allocated' : 'Address restricted' }}</a>
                <span v-else>{{ addressVisible ? 'Not allocated' : 'Address restricted' }}</span>
                <span v-if="!deposit" class="ml-2 text-xs text-consoleTextDim">{{ row.addressType }}</span>
                <span v-if="deposit && row.routing_tag != null" class="ml-2 console-figure text-xs text-consoleTextDim">tag {{ row.routing_tag }}</span>
              </td>
              <td v-if="deposit" class="whitespace-nowrap text-consoleTextDim">{{ row.addressType }}</td>
              <td v-else><div class="flex flex-wrap items-center gap-2"><span v-for="asset in row.balances" :key="asset.chain_asset_id || asset.asset_key" class="inline-flex items-center gap-1.5 whitespace-nowrap"><img v-if="chainLogoSrc(asset.logo_url)" :src="chainLogoSrc(asset.logo_url)" alt="" class="h-4 w-4 object-contain" />{{ asset.symbol }}<span v-if="asset.standard !== 'native'" class="text-[11px] text-consoleTextDim">{{ asset.standard }}</span></span><span v-if="!row.balances.length" class="text-consoleTextDim">{{ balancesVisible ? 'No assets recorded' : 'Balances restricted' }}</span></div></td>
              <td v-if="deposit" class="acceptance-cell">
                <span class="status-pill" :class="`status-${row.acceptance.tone}`">{{ row.acceptance.label }}</span>
                <span v-if="row.acceptance.detail" class="mt-1 block text-xs" :class="row.acceptance.tone === 'negative' ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ row.acceptance.detail }}</span>
                <span v-if="row.acceptance.tone === 'positive'" class="ml-2 text-xs text-consoleTextDim">history complete {{ date(row.history_sync_completed_at) }}</span>
                <a v-if="row.acceptance.tone === 'negative' && mayReadSync" :href="syncHref(row.blockchain_id)" class="mt-1 block text-xs text-consoleLink">Review chain sync →</a>
              </td>
              <td v-else-if="!balancesVisible" class="text-right text-consoleTextDim">Restricted</td>
              <td v-else class="text-right">
                <span v-if="row.valuation.rows.some((asset) => asset.usd !== null)" class="console-figure whitespace-nowrap" :title="row.valuation.total">{{ money(row.valuation.total) }} USD</span>
                <span v-else class="text-consoleWarning">Unknown</span>
                <span v-if="!row.balances.length" class="mt-1 block text-xs text-consoleTextDim">{{ row.history_sync_status === 'completed' ? 'No balance evidence' : 'History not complete' }}</span>
                <span v-else-if="row.valuation.partial.length" class="mt-1 block text-xs text-consoleWarning">History {{ row.history_sync_status || 'not tracked' }}</span>
                <span v-else-if="row.valuation.unvalued.length" class="mt-1 block text-xs text-consoleWarning">{{ row.valuation.unvalued.map((asset) => `${asset.asset.symbol} excluded — ${asset.reason}`).join('; ') }}</span>
                <span v-if="row.valuation.provisional.length" class="mt-1 block text-xs text-consoleWarning">Provisional rate</span>
              </td>
              <td v-if="!deposit" class="whitespace-nowrap console-figure text-xs text-consoleTextDim">{{ !balancesVisible ? 'Restricted' : date(row.last_activity_at) || (row.history_sync_status === 'completed' && !row.balances.some((asset) => asset.transaction_count !== '0') ? 'No movements' : 'Not available') }}</td>
              <td class="whitespace-nowrap console-figure text-xs text-consoleTextDim">{{ date(row.created_at) || '—' }}</td>
            </tr>
            <tr v-if="!shownRows.length"><td :colspan="6" class="py-8 text-center text-consoleTextDim">{{ loading ? 'Reading wallets…' : error ? 'The catalogue could not be read.' : 'No wallets match these filters.' }}</td></tr>
          </tbody>
        </table>
      </div>
      <footer class="mt-3 flex flex-wrap items-center gap-3 text-xs text-consoleTextDim">
        <span>Showing <span class="console-figure text-consoleText">{{ total ? (page - 1) * limit + 1 : 0 }}–{{ Math.min(page * limit, total) }}</span> of <span class="console-figure text-consoleText">{{ total }}</span> {{ deposit ? 'deposit addresses' : 'wallets' }} · {{ sortDescription }}</span>
        <div class="ml-auto flex items-center gap-2">
          <label for="wallet-rows">Rows</label><select id="wallet-rows" v-model.number="limit" class="control"><option :value="25">25</option><option :value="50">50</option><option :value="100">100</option></select>
          <button type="button" class="control" :disabled="loading || page <= 1" @click="goPage(page - 1)">Previous</button>
          <label for="wallet-page">Page</label><input id="wallet-page" type="number" class="control page-number" :value="page" min="1" :max="pages" @change="goPage(Number(($event.target as HTMLInputElement).value))" /><span>of {{ pages }}</span>
          <button type="button" class="control" :disabled="loading || page >= pages" @click="goPage(page + 1)">Next</button>
        </div>
      </footer>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { can } from "./can";
import { chainLogoSrc } from "./chainLogo";
import { chainHue } from "./chainHue";
import { shortAddress } from "./addressDisplay";
import { formatConsoleDateTime as date } from "./consoleDate";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { addExactDecimals, formatAssetAmount } from "./exactDecimal";
import { valueWallet, type AssetBalance } from "./walletValuation";
import { depositAcceptance, walletAddressType } from "./walletListState";
import type { Rate } from "./rates";

const props = defineProps<{ adminUser?: unknown; deposit?: boolean }>();
const core = useCoreStore();
const adminUser = computed(() => props.adminUser ?? core.adminUser);
type Row = { id: string; blockchain_id: string; chain_name: string; network: string; family_name: string; logo_url: string | null; address: string | null; actual_address_type: string | null; external_id?: string; routing_tag?: string | null; status: string; history_sync_status: string | null; history_sync_failure_message?: string | null; history_sync_completed_at?: string | null; failure_message?: string | null; created_at: string; last_activity_at?: string | null; balances: AssetBalance[] };
const route = useRoute();
const router = useRouter();
const resource = props.deposit ? "deposit_wallets" : "wallets";
const mayRead = computed(() => can(adminUser.value, `${resource}:list`));
const mayShow = computed(() => can(adminUser.value, `${resource}:show`));
const mayFilter = computed(() => can(adminUser.value, `${resource}:filter`));
const mayReadSync = computed(() => can(adminUser.value, 'chain_sync_checkpoints:list'));
const rows = ref<Row[]>([]);
const chains = ref<{ id: string; name: string; network: string }[]>([]);
const chain = ref(String(route.query.chain || ''));
const search = ref(String(route.query.search || ''));
const notAccepting = ref(route.query.not_accepting === 'true');
const sort = ref(String(route.query.sort || (props.deposit ? 'created' : 'chain')));
const direction = ref(route.query.direction === 'asc' || route.query.direction === 'desc' ? route.query.direction : props.deposit ? 'desc' : 'asc');
const limit = ref([25, 50, 100].includes(Number(route.query.limit)) ? Number(route.query.limit) : 25);
const page = ref(Math.max(1, Number(route.query.page) || 1));
const total = ref(0), chainCount = ref(0), accepting = ref(0), syncing = ref(0), blocked = ref(0);
const addressVisible = ref(false), filtersOpen = ref(false), loading = ref(false), loaded = ref(false), error = ref('');
const balancesVisible = ref(false);
const rates = ref<Rate[] | null>(null);
const now = ref(Date.now());
const pages = computed(() => Math.max(1, Math.ceil(total.value / limit.value)));
const shownRows = computed(() => rows.value.map((row) => ({ ...row, balances: row.balances ?? [], addressType: walletAddressType(row.address, row.actual_address_type, row.family_name), acceptance: depositAcceptance(row), valuation: valueWallet(row.balances ?? [], rates.value, now.value) })));
const valuedTotal = computed(() => shownRows.value.reduce((sum, row) => addExactDecimals(sum, row.valuation.total), '0'));
const hasValuation = computed(() => shownRows.value.some((row) => row.valuation.rows.some((asset) => asset.usd !== null)));
const unvalued = computed(() => shownRows.value.filter((row) => !row.balances.length || row.valuation.unvalued.length).length);
const provisional = computed(() => shownRows.value.some((row) => row.valuation.provisional.length));
const money = (value: string) => { const amount = formatAssetAmount(value, 2); if (amount.text.includes('<') || amount.text === '-') return amount.text; const [whole, decimal = ''] = amount.text.split('.'); return `${whole}.${decimal.padEnd(2, '0')}`; };
const detailHref = (id: string) => `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(id)}`;
const syncHref = (id: string) => `${CONSOLE_BASE_URL}/resource/chain_sync_checkpoints?filter__blockchain_id__eq=${encodeURIComponent(JSON.stringify(id))}`;
const sortState = (name: string): 'ascending' | 'descending' | 'none' => sort.value === name ? direction.value === 'asc' ? 'ascending' : 'descending' : 'none';
const sortArrow = (name: string) => sort.value === name ? direction.value === 'asc' ? '↑' : '↓' : '↕';
const sortDescription = computed(() => sort.value === 'created' ? direction.value === 'desc' ? 'newest first' : 'oldest first' : `sorted by ${sort.value}${sort.value === 'chain' && !props.deposit ? ', then address' : ''}`);
function setSort(name: string) { direction.value = sort.value === name && direction.value === 'asc' ? 'desc' : 'asc'; sort.value = name; reload(); }
function goPage(value: number) { page.value = Math.max(1, Math.min(pages.value, Math.floor(value) || 1)); void load(); }
function reload() { page.value = 1; void load(); }
function refresh() { void load(); void loadRates(); }
function clearFilters() { search.value = ''; chain.value = ''; notAccepting.value = false; }

let request = 0;
async function load() {
  if (!mayRead.value) return;
  const current = ++request;
  loading.value = true;
  error.value = '';
  const query = new URLSearchParams({ page: String(page.value), limit: String(limit.value), sort: sort.value, direction: direction.value });
  if (chain.value) query.set('chain', chain.value);
  if (search.value.trim()) query.set('search', search.value.trim());
  if (notAccepting.value) query.set('not_accepting', 'true');
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/${props.deposit ? 'deposit-wallets' : 'wallets'}/list?${query}`, { cache: 'no-store' });
    const body = await response.json();
    if (!response.ok) throw new Error(body.error || 'Could not read wallets.');
    if (current !== request) return;
    rows.value = body.rows;
    chains.value = body.chains;
    total.value = Number(body.total);
    chainCount.value = Number(body.chain_count);
    page.value = body.page;
    accepting.value = Number(body.accepting || 0);
    syncing.value = Number(body.syncing || 0);
    blocked.value = Number(body.blocked || 0);
    addressVisible.value = body.address_visible === true;
    balancesVisible.value = body.balances_visible === true;
    loaded.value = true;
    await router.replace({ query: Object.fromEntries(query) });
  } catch (cause) { if (current === request) error.value = cause instanceof Error ? cause.message : 'Could not read wallets.'; }
  finally { if (current === request) loading.value = false; }
}
async function loadRates() {
  if (props.deposit || !can(adminUser.value, 'custom:reference.read')) return;
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/rates`, { cache: 'no-store' });
    const body = await response.json();
    rates.value = response.ok && body.quote_currency === 'USD' && Array.isArray(body.data) ? body.data : null;
  } catch { rates.value = null; }
  now.value = Date.now();
}
let debounce: ReturnType<typeof setTimeout>;
let clock: ReturnType<typeof setInterval>;
watch([search, chain, notAccepting, limit], () => { clearTimeout(debounce); debounce = setTimeout(reload, 250); });
watch(mayRead, (allowed) => { if (allowed) refresh(); });
onMounted(() => { void load(); void loadRates(); clock = setInterval(() => { now.value = Date.now(); }, 10000); });
onBeforeUnmount(() => { ++request; clearTimeout(debounce); clearInterval(clock); });
</script>

<style scoped>
.control { @apply border border-consoleLineStrong bg-consoleSurface; min-height: 32px; border-radius: 4px; padding: 4px 10px; font-size: 13px; color: inherit; }
.control:disabled { opacity: .45; cursor: default; }
.control:focus-visible, a:focus-visible, th button:focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 2px; }
.control.search { @apply bg-consolePage border-consoleFieldEdge; width: 260px; }
.page-number { width: 50px; }
th { @apply border-b border-consoleLineStrong; height: 34px; padding: 0 12px; white-space: nowrap; font-weight: 600; }
th button { min-height: 34px; display: flex; align-items: center; gap: 6px; width: 100%; text-align: left; font: inherit; text-transform: inherit; letter-spacing: inherit; }
td { @apply border-b border-consoleLine; height: 39px; padding: 8px 12px; vertical-align: middle; }
tr:last-child td { border-bottom: 0; }
tbody tr:hover { @apply bg-consoleRaised; }
.acceptance-cell { min-width: 225px; max-width: 340px; }
.status-pill { display: inline-block; border: 1px solid; border-radius: 999px; padding: 1px 7px; font-size: 12px; white-space: nowrap; }
.status-positive { @apply text-pillPositiveText bg-pillPositiveFill border-pillPositiveEdge; }
.status-negative { @apply text-pillNegativeText bg-pillNegativeFill border-pillNegativeEdge; }
.status-warning { @apply text-pillWarningText bg-pillWarningFill border-pillWarningEdge; }
@media (max-width: 720px) { .wallet-catalogue { padding: 16px; } .control.search { width: 200px; } }
</style>
