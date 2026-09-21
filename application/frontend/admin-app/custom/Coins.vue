<template>
  <main class="coin-page p-6 text-consoleText" :aria-busy="loading">
    <header class="mb-5 flex flex-wrap items-start justify-between gap-4">
      <div class="max-w-[850px]">
        <h1 class="text-xl font-semibold">Coins</h1>
        <p class="mt-1 text-[13px] leading-5 text-consoleTextDim">Logical assets the ledger prices and credits. Quoted gates whether the rate collector asks for a price — it does not gate deposits. Expand a coin to see the networks it is deployed on.</p>
      </div>
      <a v-if="can(user, 'coins:create')" :href="`${CONSOLE_BASE_URL}/resource/coins/create`" class="coin-primary">Create coin</a>
    </header>
    <p v-if="!mayRead" class="text-sm text-consoleTextDim">Your role cannot read coins.</p>
    <p v-for="message in errors" :key="message" role="alert" class="mb-3 text-sm text-consoleNegative">{{ message }}</p>
    <section v-if="mayRead" class="overflow-hidden rounded-md border border-consoleLineStrong bg-consoleSurface" aria-label="Coin registry">
      <div class="flex flex-wrap items-center justify-between gap-3 border-b border-consoleLine px-4 py-3">
        <span class="text-xs text-consoleTextDim">{{ coins.length }} coins<template v-if="deploymentsReadable"> · {{ deploymentCount }} deployments</template></span>
        <div class="flex items-center gap-2">
          <button v-if="can(user, 'coins:filter')" class="coin-button" type="button" :aria-expanded="filterOpen" aria-controls="coin-filters" @click="filterOpen = !filterOpen">Filter<span v-if="search || quotedFilter"> · on</span></button>
          <button class="coin-button" type="button" :disabled="loading" @click="load">{{ loading ? 'Reading…' : 'Refresh' }}</button>
        </div>
      </div>
      <div v-if="filterOpen && can(user, 'coins:filter')" id="coin-filters" class="flex flex-wrap items-end gap-4 border-b border-consoleLine bg-consoleRaised p-4">
        <label class="text-xs text-consoleTextDim">Coin<input v-model="search" type="search" class="coin-input mt-1 block" placeholder="Name, symbol or code" @input="page = 0" /></label>
        <label class="text-xs text-consoleTextDim">Quoted<select v-model="quotedFilter" class="coin-input mt-1 block" @change="page = 0"><option value="">All coins</option><option value="quoted">Quoted</option><option value="off">Off</option></select></label>
        <button type="button" class="coin-button" @click="search = ''; quotedFilter = ''; page = 0">Clear</button>
      </div>
      <div class="overflow-x-auto">
        <table class="w-full min-w-[850px] text-left text-[13px]">
          <thead class="bg-consoleRaised text-xs uppercase tracking-wide text-consoleTextDim"><tr>
            <th :aria-sort="descending ? 'descending' : 'ascending'"><button type="button" class="inline-flex items-center gap-2 text-consoleText" @click="descending = !descending">Coin <span class="text-consoleLink" aria-hidden="true">{{ descending ? '↓' : '↑' }}</span></button></th>
            <th>Quoted</th><th class="text-right">Deployments</th><th>Rate sources</th><th>Last quote</th><th class="text-right">Price</th>
          </tr></thead>
          <tbody>
            <template v-for="coin in visibleCoins" :key="coin.id">
              <tr :class="expanded === coin.id ? 'bg-consoleSelected' : ''">
                <td><div class="flex items-center gap-2">
                  <button type="button" class="flex h-7 w-7 shrink-0 items-center justify-center rounded hover:bg-consoleRaised disabled:opacity-40" :disabled="!deploymentsReadable" :aria-label="`${expanded === coin.id ? 'Collapse' : 'Expand'} deployments of ${coin.name}`" :aria-expanded="expanded === coin.id" :aria-controls="`deployments-${coin.id}`" @click="expanded = expanded === coin.id ? '' : coin.id">
                    <svg class="h-3.5 w-3.5" :class="expanded === coin.id ? 'rotate-90' : ''" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><path d="m6 3 5 5-5 5" /></svg>
                  </button>
                  <img v-if="chainLogoSrc(coin.logo_url)" :src="chainLogoSrc(coin.logo_url)" alt="" class="h-6 w-6 shrink-0 object-contain" />
                  <span v-else class="flex h-6 w-6 shrink-0 items-center justify-center rounded-full border border-consoleLineStrong bg-consoleRaised text-xs font-semibold" aria-hidden="true">{{ coin.symbol.slice(0, 2) }}</span>
                  <a v-if="can(user, 'coins:show')" :href="`${CONSOLE_BASE_URL}/resource/coins/show/${encodeURIComponent(coin.id)}`" class="coin-link font-semibold">{{ coin.name }} <span class="ml-1 font-mono text-xs font-normal text-consoleTextFaint">{{ coin.code }}</span></a>
                  <span v-else class="font-semibold">{{ coin.name }} <span class="ml-1 font-mono text-xs font-normal text-consoleTextFaint">{{ coin.code }}</span></span>
                </div></td>
                <td><span class="coin-pill" :class="coin.is_active ? 'border-pillPositiveEdge bg-pillPositiveFill text-consolePositive' : 'border-pillNeutralEdge bg-pillNeutralFill text-consoleTextDim'"><span aria-hidden="true">•</span> {{ coin.is_active ? 'Quoted' : 'Off' }}</span></td>
                <td class="text-right font-mono">{{ deploymentsReadable ? deployments(coin.id).length : '—' }}</td>
                <td class="text-xs text-consoleTextDim">{{ sources(coin).join(' · ') || 'no rate source configured' }}</td>
                <td class="whitespace-nowrap text-xs text-consoleTextDim">{{ quoteTime(coin) }}</td>
                <td class="text-right">
                  <template v-if="rateOf(coin)?.price != null"><span class="font-mono" :title="formatAssetAmount(rateOf(coin)!.price).exact">{{ formatAssetAmount(rateOf(coin)!.price).text }}<span v-if="formatAssetAmount(rateOf(coin)!.price).truncated">…</span></span><span class="ml-1 text-xs text-consoleTextDim">USD</span><div v-if="rateOf(coin)?.status !== 'fresh'" class="text-xs text-consoleTextDim">{{ rateOf(coin)?.status }} reference</div></template>
                  <span v-else class="text-xs text-consoleTextFaint">{{ ratesLoaded ? 'withheld' : 'unavailable' }}</span>
                </td>
              </tr>
              <tr v-if="expanded === coin.id" :id="`deployments-${coin.id}`" class="bg-consolePage">
                <td colspan="6" class="deployment-panel">
                  <div class="mb-3"><h2 class="text-sm font-semibold">Deployments of {{ coin.name }}</h2><p class="mt-1 text-xs text-consoleTextDim">One row per network contract this coin is admitted on. A deployment must be admitted and enabled before the sweep lane touches it.</p></div>
                  <table class="w-full text-xs"><thead class="bg-consoleRaised text-consoleTextDim"><tr><th>Network</th><th>Standard</th><th>Contract</th><th class="text-right">Decimals</th><th>State</th><th>Sweep</th></tr></thead><tbody>
                    <tr v-for="deployment in deployments(coin.id)" :key="deployment.id">
                      <td><a v-if="can(user, 'blockchains:show')" :href="`${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(deployment.networkId)}`" class="coin-link font-medium">{{ networkName(deployment.networkId) }}</a><span v-else>{{ networkName(deployment.networkId) }}</span></td>
                      <td>{{ standardName(deployment.standard) }}</td>
                      <td><code :title="deployment.contract">{{ shortIdentity(deployment.contract) }}</code><button v-if="deployment.contract !== 'native'" type="button" class="ml-2 inline-flex h-6 w-6 items-center justify-center rounded border border-consoleLineStrong text-consoleTextDim" :aria-label="`Copy contract ${deployment.contract}`" @click="copy(deployment.contract)"><svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" aria-hidden="true"><rect x="5" y="5" width="8" height="8" rx="1"/><path d="M10 5V2H2v8h3"/></svg></button></td>
                      <td class="text-right font-mono">{{ deployment.decimals ?? '—' }}</td>
                      <td><span class="coin-pill" :class="deployment.asset?.state === 'active' ? 'border-pillPositiveEdge bg-pillPositiveFill text-consolePositive' : 'border-pillNeutralEdge bg-pillNeutralFill text-consoleTextDim'">{{ stateOf(deployment) }}</span></td>
                      <td><span class="coin-pill" :class="deployment.asset?.capabilities.sweep ? 'border-pillPositiveEdge bg-pillPositiveFill text-consolePositive' : 'border-pillNeutralEdge bg-pillNeutralFill text-consoleTextDim'">{{ assetsLoaded ? deployment.asset?.capabilities.sweep ? 'Enabled' : 'Off' : 'Unknown' }}</span></td>
                    </tr>
                    <tr v-if="!deployments(coin.id).length"><td colspan="6" class="text-consoleTextDim">This coin has no deployments.</td></tr>
                  </tbody></table>
                  <div v-if="can(user, 'custom:blockchains.configure') && can(user, 'custom:reference.read')" class="mt-4 flex flex-wrap items-center gap-4"><AddToken :admin-user="user"/><div><h3 class="text-xs font-medium">Add a deployment</h3><p class="mt-1 text-xs text-consoleTextDim">Choose {{ coin.name }} as the ledger coin. The contract is verified against the node before admission.</p></div></div>
                </td>
              </tr>
            </template>
            <tr v-if="!visibleCoins.length"><td colspan="6" class="py-8 text-center text-consoleTextDim">{{ loading ? 'Reading coins…' : 'No coins match these filters.' }}</td></tr>
          </tbody>
        </table>
      </div>
      <footer class="flex flex-wrap items-center justify-between gap-4 border-t border-consoleLine px-4 py-3 text-xs text-consoleTextDim">
        <div><p>{{ filteredCoins.length <= pageSize ? `Showing all ${filteredCoins.length} coins` : `Showing ${page * pageSize + 1}–${Math.min((page + 1) * pageSize, filteredCoins.length)} of ${filteredCoins.length} coins` }}</p><p v-if="unmappedCount" class="mt-1">{{ unmappedCount }} {{ unmappedCount === 1 ? 'coin carries' : 'coins carry' }} no rate source, so the ledger cannot price them — their balances stay in native units.</p></div>
        <div class="flex items-center gap-3"><label>Rows per page <select v-model.number="pageSize" class="coin-input ml-2" @change="page = 0"><option :value="25">25</option><option :value="50">50</option></select></label><template v-if="filteredCoins.length > pageSize"><button type="button" class="coin-button" :disabled="page === 0" @click="page--">Previous</button><button type="button" class="coin-button" :disabled="(page + 1) * pageSize >= filteredCoins.length" @click="page++">Next</button></template></div>
      </footer>
    </section>
    <p class="mt-3 text-xs text-consoleTextDim" role="status">{{ copyStatus }}</p>
    <p v-if="usesCoinranking" class="mt-2 text-xs text-consoleTextDim">Data provided by <a href="https://coinranking.com" target="_blank" rel="noopener noreferrer" class="underline">Coinranking</a>.</p>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { useCoreStore } from '@/stores/core';
import { callAdminForthApi } from '@/utils';
import AddToken from './AddToken.vue';
import { can } from './can';
import { CONSOLE_BASE_URL } from './consoleUrl';
import { chainLogoSrc } from './chainLogo';
import { catalogResource, runtimeCatalog } from './catalogData';
import { deploymentsFor, networkLabel, type CatalogNetwork, type CatalogToken, type CoinDeployment } from './coinDeployments';
import type { NetworkAsset } from './addToken';
import type { Rate, RatesResponse } from './rates';
import { formatAssetAmount } from './exactDecimal';
import { formatConsoleDateTime } from './consoleDate';

type Coin = { id: string; name: string; symbol: string; code: string; logo_url: string; is_active: boolean; meta: unknown };
const core = useCoreStore();
const user = computed(() => core.adminUser);
const mayRead = computed(() => can(user.value, 'coins:list'));
const coins = ref<Coin[]>([]);
const tokens = ref<CatalogToken[]>([]);
const networks = ref<CatalogNetwork[]>([]);
const runtimeNetworks = ref<CatalogNetwork[]>([]);
const assets = ref<NetworkAsset[]>([]);
const rates = ref<Rate[]>([]);
const tokensLoaded = ref(false);
const assetsLoaded = ref(false);
const networksLoaded = ref(false);
const ratesLoaded = ref(false);
const loading = ref(false);
const errors = ref<string[]>([]);
const expanded = ref('');
const filterOpen = ref(false);
const search = ref('');
const quotedFilter = ref('');
const descending = ref(false);
const pageSize = ref(25);
const page = ref(0);
const copyStatus = ref('');
const deploymentsReadable = computed(() => tokensLoaded.value || assetsLoaded.value);
const deploymentMap = computed(() => new Map(coins.value.map(coin => [coin.id, deploymentsFor(coin.id, tokens.value, assets.value).sort((a, b) => networkName(a.networkId).localeCompare(networkName(b.networkId)))])));
const deployments = (id: string) => deploymentMap.value.get(id) || [];
const deploymentCount = computed(() => [...deploymentMap.value.values()].reduce((count, rows) => count + rows.length, 0));
const networkName = (id: string) => { const row = networks.value.find(n => n.id === id) || runtimeNetworks.value.find(n => n.id === id); return row ? networkLabel(row) : id; };
const rateOf = (coin: Coin) => rates.value.find(rate => rate.coin_id === coin.id);
const quoteTime = (coin: Coin) => formatConsoleDateTime(rateOf(coin)?.as_of) || (ratesLoaded.value ? 'no quote available' : 'unavailable');
const standardName = (value: string) => ({ native: 'Native', erc20: 'ERC-20', trc20: 'TRC-20', bep20: 'BEP-20', spl: 'SPL' }[value.toLowerCase()] || value);
const shortIdentity = (value: string) => value.length > 20 ? `${value.slice(0, 8)}…${value.slice(-5)}` : value;
const stateOf = (row: CoinDeployment) => {
  if (row.asset) return ({ active: 'Active', pending_validation: 'Admitted', pending_backfill: 'Backfilling', quarantined: 'Quarantined', rejected: 'Rejected' }[row.asset.state] || row.asset.state);
  if (!assetsLoaded.value || !networksLoaded.value) return 'Unknown';
  return runtimeNetworks.value.some(network => network.id === row.networkId) ? 'Not admitted' : 'Not running';
};
function sources(coin: Coin): string[] {
  let meta = coin.meta;
  if (typeof meta === 'string') { try { meta = JSON.parse(meta); } catch { return []; } }
  const sourceMap = (meta as { rate_sources?: unknown } | null)?.rate_sources;
  return sourceMap && typeof sourceMap === 'object' && !Array.isArray(sourceMap) ? Object.keys(sourceMap).sort().map(name => name.charAt(0).toUpperCase() + name.slice(1)) : [];
}
const unmappedCount = computed(() => coins.value.filter(coin => !sources(coin).length).length);
const usesCoinranking = computed(() => coins.value.some(coin => sources(coin).includes('Coinranking')));
const filteredCoins = computed(() => coins.value.filter(coin => (!search.value || `${coin.name} ${coin.symbol} ${coin.code}`.toLowerCase().includes(search.value.toLowerCase())) && (!quotedFilter.value || coin.is_active === (quotedFilter.value === 'quoted'))).sort((a, b) => (descending.value ? -1 : 1) * a.name.localeCompare(b.name)));
const visibleCoins = computed(() => filteredCoins.value.slice(page.value * pageSize.value, (page.value + 1) * pageSize.value));

async function copy(value: string) {
  try { await navigator.clipboard.writeText(value); copyStatus.value = 'Contract copied.'; } catch { copyStatus.value = 'Could not copy the contract. Select and copy the full value from its network page.'; }
}
async function load() {
  if (!mayRead.value || loading.value) return;
  loading.value = true;
  errors.value = [];
  const jobs: Promise<unknown>[] = [catalogResource<Coin>(callAdminForthApi, user.value, 'coins', 'name').then(rows => { coins.value = rows; })];
  if (can(user.value, 'tokens:list')) jobs.push(catalogResource<CatalogToken>(callAdminForthApi, user.value, 'tokens', 'id').then(rows => { tokens.value = rows; tokensLoaded.value = true; }));
  if (can(user.value, 'blockchains:list')) jobs.push(catalogResource<CatalogNetwork>(callAdminForthApi, user.value, 'blockchains', 'name').then(rows => { networks.value = rows; }));
  if (can(user.value, 'custom:reference.read')) {
    jobs.push(runtimeCatalog<NetworkAsset>(user.value, 'assets').then(rows => { assets.value = rows; assetsLoaded.value = true; }));
    jobs.push(runtimeCatalog<CatalogNetwork>(user.value, 'networks').then(rows => { runtimeNetworks.value = rows; networksLoaded.value = true; }));
    jobs.push((async () => {
      const response = await fetch(`${CONSOLE_BASE_URL}/api/rates`, { cache: 'no-store', signal: AbortSignal.timeout(15000) });
      const body: RatesResponse = await response.json();
      if (!response.ok || !Array.isArray(body.data)) throw new Error('Rates could not be read.');
      rates.value = body.data; ratesLoaded.value = true;
    })());
  }
  for (const result of await Promise.allSettled(jobs)) if (result.status === 'rejected') errors.value.push(result.reason instanceof Error ? result.reason.message : 'Part of the coin registry could not be read.');
  page.value = 0;
  loading.value = false;
}
onMounted(load);
</script>

<style scoped>
th { padding: 10px 12px; font-weight: 600; }
td { padding: 8px 12px; border-top: 1px solid theme('colors.consoleLine'); }
.deployment-panel { padding: 18px 24px 18px 48px; border-left: 2px solid theme('colors.consoleLink'); }
.coin-pill { display: inline-flex; align-items: center; gap: 5px; min-height: 22px; padding: 0 9px; border-width: 1px; border-radius: 999px; white-space: nowrap; font-size: 12px; }
.coin-button,.coin-primary { display: inline-flex; align-items: center; min-height: 32px; padding: 0 12px; border: 1px solid theme('colors.consoleLineLoud'); border-radius: 4px; font-size: 13px; }
.coin-button { background: theme('colors.consoleRaised'); }
.coin-primary { background: theme('colors.consoleLink'); color: theme('colors.consoleShell'); border-color: theme('colors.consoleLink'); font-weight: 600; }
.coin-button:disabled { opacity: .45; cursor: default; }
.coin-link { text-decoration: underline; text-decoration-color: theme('colors.consoleLineLoud'); text-underline-offset: 4px; }
.coin-input { min-height: 32px; padding: 3px 8px; border: 1px solid theme('colors.consoleLineLoud'); border-radius: 4px; background: theme('colors.consolePage'); color: theme('colors.consoleText'); }
button:focus-visible,a:focus-visible,input:focus-visible,select:focus-visible { outline: 2px solid theme('colors.consoleLink'); outline-offset: 3px; }
@media (max-width: 640px) { .coin-page { padding: 16px; } }
</style>
