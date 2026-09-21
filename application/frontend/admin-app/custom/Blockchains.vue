<template>
  <section class="blockchains-page text-consoleText" :aria-busy="loading">
    <header class="page-heading">
      <div><h1>Blockchains</h1><p>Every concrete network this deployment knows, grouped by mode. {{ otherModeLabel }} rows are records only while this deployment runs in {{ mode }} mode.</p></div>
      <div class="heading-actions"><AddEVMChain :admin-user="session" /><AddToken :admin-user="session" /></div>
    </header>
    <div class="list-toolbar">
      <span>Sorted by mode, then {{ sortKey === 'name' ? 'network' : sortKey }}</span>
      <div class="toolbar-actions"><button v-if="can(session, 'blockchains:filter')" type="button" class="secondary-button" :aria-expanded="filterOpen" @click="filterOpen = !filterOpen">Filter</button><button type="button" class="secondary-button" :disabled="loading" @click="reload">{{ loading ? 'Refreshing…' : 'Refresh' }}</button><button v-if="can(session, 'custom:sweeps.run')" type="button" class="secondary-button" :aria-expanded="sweepOpen" @click="sweepOpen = !sweepOpen">Run a sweep cycle…</button></div>
    </div>
    <div v-if="filterOpen && can(session, 'blockchains:filter')" class="filter-panel">
      <label>Network <input v-model="search" type="search" placeholder="Search network name" /></label>
      <label>Mode <select v-model="modeFilter"><option value="">All modes</option><option value="testnet">Testnet</option><option value="mainnet">Mainnet</option></select></label>
      <button type="button" class="secondary-button" @click="search = ''; modeFilter = ''">Clear filters</button>
    </div>
    <div v-if="sweepOpen" class="filter-panel sweep-picker">
      <label>Network <select v-model="sweepId"><option value="">Choose a network</option><option v-for="network in currentNetworks" :key="network.id" :value="network.id">{{ network.name }} · {{ network.network }}</option></select></label>
      <SweepNow v-if="sweepNetwork" :key="sweepId" :record="sweepNetwork" :admin-user="session" />
      <p>Opens a consolidation session. The lane checks its policy and enabled assets before proceeding.</p>
    </div>
    <p v-if="error" role="alert" class="message text-consoleNegative">{{ error }}</p>
    <p v-if="detailError" class="message text-consoleWarning">{{ detailError }}</p>
    <div class="table-wrap">
      <table>
        <caption class="sr-only">Networks grouped by deployment mode, with assets, sweep status, confirmation policy and latest observed head</caption>
        <thead><tr>
          <th :aria-sort="sortKey === 'name' ? (descending ? 'descending' : 'ascending') : 'none'"><button type="button" @click="sort('name')">Network <span aria-hidden="true">{{ sortKey === 'name' ? (descending ? '↓' : '↑') : '↕' }}</span></button></th>
          <th>Mode</th>
          <th class="numeric" :aria-sort="sortKey === 'assets' ? (descending ? 'descending' : 'ascending') : 'none'"><button type="button" @click="sort('assets')">Assets <span aria-hidden="true">{{ sortKey === 'assets' ? (descending ? '↓' : '↑') : '↕' }}</span></button></th>
          <th>Sweep</th>
          <th class="numeric" :aria-sort="sortKey === 'confirmations' ? (descending ? 'descending' : 'ascending') : 'none'"><button type="button" @click="sort('confirmations')">Confirmations <span aria-hidden="true">{{ sortKey === 'confirmations' ? (descending ? '↓' : '↑') : '↕' }}</span></button></th>
          <th>Explorer</th>
          <th class="numeric" :aria-sort="sortKey === 'head' ? (descending ? 'descending' : 'ascending') : 'none'"><button type="button" @click="sort('head')">Head block <span aria-hidden="true">{{ sortKey === 'head' ? (descending ? '↓' : '↑') : '↕' }}</span></button></th>
        </tr></thead>
        <tbody v-for="group in groups" :key="group.mode">
          <tr class="mode-group"><th scope="rowgroup" colspan="7"><span>{{ group.label }}</span><small>{{ group.mode === mode ? 'the mode this deployment runs in' : `records only while this deployment runs in ${mode} mode` }}</small></th></tr>
          <tr v-for="network in group.rows" :key="network.id">
            <td><div class="network-identity"><img v-if="logo(network)" :src="logo(network)" alt="" /><span v-else class="network-initial" :class="chainHue(network.name === 'Binance Smart Chain' ? 'bsc' : network.name)" aria-hidden="true">{{ String(network.name).charAt(0) }}</span><div><a v-if="can(session, 'blockchains:show')" :href="networkHref(network)">{{ network.name }} · {{ networkLabel(network) }}</a><strong v-else>{{ network.name }} · {{ networkLabel(network) }}</strong><small class="mono">{{ String(network.network).toLowerCase() }}</small></div></div></td>
            <td><span class="mode-badge" :class="networkMode(network)">{{ networkMode(network) === 'mainnet' ? 'Mainnet' : 'Testnet' }}</span></td>
            <td class="numeric mono" :title="details[network.id]?.error || ''">{{ assetCount(network) }}</td>
            <td><span class="sweep-state" :class="{ active: sweepState(network) === 'Sweeping' }"><span aria-hidden="true">•</span>{{ sweepState(network) }}</span></td>
            <td class="numeric mono" :title="policyTitle(network)">{{ policyLabel(network) }}</td>
            <td><a v-if="explorer(network)" class="explorer" :href="explorer(network)?.href" target="_blank" rel="noopener noreferrer">{{ explorer(network)?.hostname }} <span aria-hidden="true">↗</span><span class="sr-only"> (opens in new tab)</span></a><span v-else class="muted">Unavailable</span></td>
            <td class="numeric mono" :title="headTitle(network)"><span :class="{ muted: head(network) === 'No answer' || head(network) === 'Unavailable' }">{{ head(network) }}</span></td>
          </tr>
        </tbody>
        <tbody v-if="!pageRows.length"><tr><td colspan="7" class="empty">{{ loading ? 'Loading networks…' : 'No networks match this filter.' }}</td></tr></tbody>
      </table>
    </div>
    <footer class="table-footer"><span>{{ filtered.length <= pageSize ? `Showing all ${filtered.length} networks` : `Showing ${(page - 1) * pageSize + 1}–${Math.min(page * pageSize, filtered.length)} of ${filtered.length} networks` }}</span><div><button type="button" :disabled="page === 1" @click="page--" aria-label="Previous page">‹</button><span>Page {{ page }} of {{ pages }}</span><button type="button" :disabled="page >= pages" @click="page++" aria-label="Next page">›</button><label>Rows per page <select v-model.number="pageSize"><option>25</option><option>50</option><option>100</option></select></label></div></footer>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import { useCoreStore } from '@/stores/core';
import { callAdminForthApi } from '@/utils';
import AddEVMChain from './AddEVMChain.vue';
import AddToken from './AddToken.vue';
import SweepNow from './SweepNow.vue';
import { loadSweepAssets } from './sweeps';
import { can } from './can';
import { chainLogoSrc } from './chainLogo';
import { chainHue } from './chainHue';
import { blockchainExplorer } from './blockchainExplorer';
import { chainHeadFresh, chainPosition, chainRecordId } from './chainStatus';
import { isMainnetNetwork } from './networkMode';
import { resolveDeploymentMode } from './deploymentMode';
import { formatConsoleDateTime } from './consoleDate';
import { CONSOLE_BASE_URL } from './consoleUrl';

type Row = Record<string, any>;
type Detail = { assets?: number; lane?: boolean; error?: string };
const core = useCoreStore();
const route = useRoute();
const session = computed(() => core.adminUser);
const mode = computed(() => resolveDeploymentMode(route.meta));
const otherModeLabel = computed(() => mode.value === 'testnet' ? 'Mainnet' : 'Testnet');
const networks = ref<Row[]>([]);
const policies = ref<Record<string, Row>>({});
const checkpoints = ref<Record<string, Row>>({});
const details = ref<Record<string, Detail>>({});
const policiesReady = ref(false);
const headsReady = ref(false);
const loading = ref(false);
const error = ref('');
const detailError = ref('');
const filterOpen = ref(false);
const sweepOpen = ref(false);
const sweepId = ref('');
const search = ref('');
const modeFilter = ref('');
const sortKey = ref('name');
const descending = ref(false);
const pageSize = ref(25);
const page = ref(1);
const now = ref(Date.now());
let timer: ReturnType<typeof setInterval> | undefined;
const networkMode = (network: Row) => isMainnetNetwork(network.network) ? 'mainnet' : 'testnet';
const networkLabel = (network: Row) => { const name = String(network.network).toLowerCase(); return name.charAt(0).toUpperCase() + name.slice(1); };
const networkHref = (network: Row) => `${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(network.id)}`;
const logo = (network: Row) => can(session.value, 'custom:reference.read') ? chainLogoSrc(network.logo_url) : '';
const currentNetworks = computed(() => networks.value.filter(network => networkMode(network) === mode.value));
const sweepNetwork = computed(() => currentNetworks.value.find(network => network.id === sweepId.value));
const filtered = computed(() => networks.value.filter(network => (!modeFilter.value || networkMode(network) === modeFilter.value) && `${network.name} ${network.network}`.toLowerCase().includes(search.value.trim().toLowerCase())).slice().sort((a, b) => {
  const group = Number(networkMode(b) === mode.value) - Number(networkMode(a) === mode.value);
  if (group) return group;
  let compare = String(a.name).localeCompare(String(b.name));
  if (sortKey.value === 'assets') compare = (details.value[a.id]?.assets ?? -1) - (details.value[b.id]?.assets ?? -1);
  if (sortKey.value === 'confirmations') compare = String(policyLabel(a)).localeCompare(String(policyLabel(b)), 'en', { numeric: true });
  if (sortKey.value === 'head') {
    const position = (row: Row) => { const raw = String(checkpoints.value[row.id]?.observed_position ?? ''); return /^\d+$/.test(raw) ? BigInt(raw) : -1n; };
    compare = position(a) < position(b) ? -1 : position(a) > position(b) ? 1 : 0;
  }
  return (compare || String(a.name).localeCompare(String(b.name))) * (descending.value ? -1 : 1);
}));
const pages = computed(() => Math.max(1, Math.ceil(filtered.value.length / pageSize.value)));
const pageRows = computed(() => filtered.value.slice((page.value - 1) * pageSize.value, page.value * pageSize.value));
const groups = computed(() => [mode.value, mode.value === 'mainnet' ? 'testnet' : 'mainnet'].map(group => ({ mode: group, label: group === 'mainnet' ? 'Mainnet' : 'Testnet', rows: pageRows.value.filter(network => networkMode(network) === group) })).filter(group => group.rows.length));
watch([search, modeFilter, pageSize], () => { page.value = 1; });
function sort(key: string) { descending.value = sortKey.value === key ? !descending.value : false; sortKey.value = key; page.value = 1; }
const explorer = (network: Row) => blockchainExplorer(network.explorer_url);
function assetCount(network: Row) { return !can(session.value, 'blockchains:show') ? 'No access' : details.value[network.id]?.assets ?? (loading.value ? '…' : 'Unavailable'); }
function sweepState(network: Row) {
  if (networkMode(network) !== mode.value) return 'Not running';
  if (!can(session.value, 'blockchains:show')) return 'No access';
  const detail = details.value[network.id];
  if (detail?.lane === true) return 'Sweeping';
  if (detail?.lane === false) return 'Sweep off';
  return loading.value ? 'Loading…' : 'Unavailable';
}
function policyLabel(network: Row) {
  if (!can(session.value, 'custom:reference.read')) return 'No access';
  if (!policiesReady.value) return loading.value ? '…' : 'Unavailable';
  const policy = policies.value[network.id];
  return policy ? policy.mode === 'count' ? policy.required_confirmation_count ?? 'Unavailable' : policy.target_phase || 'Unavailable' : 'Not provisioned';
}
function policyTitle(network: Row) { const policy = policies.value[network.id]; return policy ? `Active policy v${policy.version} · ${policy.mode}` : ''; }
function head(network: Row) {
  if (networkMode(network) !== mode.value) return 'No answer';
  if (!can(session.value, 'chain_sync_checkpoints:list')) return 'No access';
  if (!headsReady.value) return loading.value ? '…' : 'Unavailable';
  const checkpoint = checkpoints.value[network.id];
  if (!checkpoint || !chainHeadFresh(checkpoint, now.value)) return 'No answer';
  return chainPosition(checkpoint.observed_position);
}
function headTitle(network: Row) { const checkpoint = checkpoints.value[network.id]; return checkpoint ? `Observed ${formatConsoleDateTime(checkpoint.node_heads_observed_at) || 'at an unknown time'}${chainHeadFresh(checkpoint, now.value) ? '' : ' — cached head is stale'}` : 'No fresh node observation'; }

async function loadRows(resourceId: string, field: string) {
  const rows: Row[] = [];
  for (let offset = 0; ; offset += 100) {
    const answer = await callAdminForthApi({ path: '/get_resource_data', method: 'POST', body: { source: 'list', resourceId, limit: 100, offset, filters: [], sort: [{ field, direction: 'asc' }] } });
    if (!answer || answer.error) throw new Error(answer?.error || `Could not read ${resourceId}.`);
    rows.push(...answer.data);
    if (answer.data.length < 100) return rows;
  }
}
async function loadPolicies() {
  const found: Record<string, Row> = {};
  let cursor = '';
  do {
    const response = await fetch(`/admin/api/networks?limit=100${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`, { cache: 'no-store', signal: AbortSignal.timeout(30000) });
    const body = await response.json();
    if (!response.ok) throw new Error(body?.error || 'Confirmation policies could not be read.');
    for (const network of body.data ?? []) if (network.confirmation_policy) found[network.id] = network.confirmation_policy;
    cursor = body.page?.next_cursor || '';
  } while (cursor);
  policies.value = found;
  policiesReady.value = true;
}
async function loadHeads() {
  const rows = await loadRows('chain_sync_checkpoints', 'node_heads_observed_at');
  const found: Record<string, Row> = {};
  for (const row of rows) {
    const id = chainRecordId(row.blockchain_id);
    if (!found[id] || String(row.node_heads_observed_at ?? '') > String(found[id].node_heads_observed_at ?? '')) found[id] = row;
  }
  checkpoints.value = found;
  headsReady.value = true;
}
async function reload() {
  if (loading.value) return;
  loading.value = true;
  error.value = '';
  detailError.value = '';
  policiesReady.value = false;
  headsReady.value = false;
  details.value = {};
  try {
    networks.value = await loadRows('blockchains', 'name');
    const reads = await Promise.allSettled([
      can(session.value, 'custom:reference.read') ? loadPolicies() : Promise.resolve(),
      can(session.value, 'chain_sync_checkpoints:list') ? loadHeads() : Promise.resolve(),
      can(session.value, 'blockchains:show') ? Promise.all(networks.value.map(async network => {
        try { const answer = await loadSweepAssets(network.id); details.value[network.id] = { assets: answer.assets.length, lane: answer.lane_enabled }; }
        catch (cause) { details.value[network.id] = { error: cause instanceof Error ? cause.message : 'Assets and sweep status could not be read.' }; }
      })) : Promise.resolve(),
    ]);
    detailError.value = reads.filter((result): result is PromiseRejectedResult => result.status === 'rejected').map(result => result.reason instanceof Error ? result.reason.message : 'Some network details are unavailable.').join(' ');
    const unread = Object.values(details.value).filter(detail => detail.error).length;
    if (unread) detailError.value += ` Assets and sweep details are unavailable for ${unread} ${unread === 1 ? 'network' : 'networks'}.`;
    page.value = Math.min(page.value, pages.value);
  } catch (cause) { error.value = cause instanceof Error ? cause.message : 'The network catalog could not be read.'; }
  finally { loading.value = false; now.value = Date.now(); }
}
onMounted(() => { void reload(); timer = setInterval(() => { now.value = Date.now(); }, 1000); });
onBeforeUnmount(() => clearInterval(timer));
</script>

<style scoped>
.blockchains-page{padding:18px 24px 24px;font-size:13px}.page-heading,.heading-actions,.list-toolbar,.toolbar-actions,.table-footer,.table-footer>div{display:flex;align-items:center;gap:8px}.page-heading{align-items:flex-start;justify-content:space-between;gap:16px;margin-bottom:16px}.page-heading h1{font-size:20px;font-weight:600;letter-spacing:-.01em;margin:0 0 4px}.page-heading p{max-width:720px;color:#9AA7B4;line-height:1.45;margin:0}.heading-actions{flex-shrink:0}.list-toolbar{justify-content:space-between;color:#9AA7B4;margin-bottom:12px}.secondary-button{min-height:32px;padding:0 12px;border:1px solid #38475A;border-radius:4px;color:#E9EEF4;background:#151C23;white-space:nowrap}.secondary-button:hover{background:#1C242D}.secondary-button:disabled{opacity:.5}.filter-panel{display:flex;align-items:flex-end;gap:12px;padding:12px;background:#151C23;border:1px solid #2C3742;border-radius:4px;margin-bottom:12px}.filter-panel label{display:grid;gap:5px;color:#9AA7B4}.filter-panel input,.filter-panel select,.table-footer select{border:1px solid #38475A;border-radius:4px;background:#151C23;color:#E9EEF4;padding:6px 8px;font:inherit}.sweep-picker{flex-wrap:wrap}.sweep-picker p{flex-basis:100%;color:#9AA7B4;font-size:12px}.message{margin:12px 0}.table-wrap{overflow:auto;border:1px solid #2C3742;border-radius:6px;background:#151C23}table{width:100%;border-collapse:collapse;text-align:left;white-space:nowrap}thead{background:#1C242D}thead th{height:34px;padding:0 12px;border-bottom:1px solid #2C3742;color:#9AA7B4;font-size:12px;font-weight:600;text-transform:uppercase;letter-spacing:.04em}thead button{width:100%;height:34px;text-align:inherit}thead button span{margin-left:4px}td{height:54px;padding:7px 12px;border-bottom:1px solid #212B35}tbody:last-child tr:last-child td{border-bottom:0}tbody tr:not(.mode-group):hover{background:#18212A}.mode-group{background:#131A21;box-shadow:inset 3px 0 #3E4B58}.mode-group th{height:34px;padding:0 16px;font-weight:400;border-top:1px solid #2C3742;border-bottom:1px solid #212B35}.mode-group th>span{text-transform:uppercase;font-size:12px;font-weight:700;letter-spacing:.08em;color:#9AA7B4}.mode-group small{margin-left:12px;color:#85909C;font-size:12px}.network-identity{display:flex;gap:10px;align-items:center}.network-identity img,.network-initial{width:26px;height:26px;flex-shrink:0;object-fit:contain}.network-initial{border-radius:50%;display:flex;align-items:center;justify-content:center;background:#273443;font-weight:600}.network-identity a,.network-identity strong{font-weight:600;color:#E9EEF4}.network-identity a{border-bottom:1px solid #38475A}.network-identity small{display:block;font-size:12px;color:#9AA7B4;margin-top:2px}.mono{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-variant-numeric:tabular-nums}.numeric{text-align:right}.mode-badge{display:inline-block;border:1px solid #3E4B58;background:#1C242D;color:#B7C2CE;border-radius:99px;font-size:12px;padding:1px 7px}.mode-badge.mainnet{border-color:#694D20;background:#2C2417;color:#FFBE55}.sweep-state{display:inline-flex;align-items:center;gap:5px;color:#9AA7B4}.sweep-state.active{color:#3BD19B}.sweep-state>span{font-size:17px}.explorer{color:#9AA7B4}.explorer:hover{color:#6BA6FF}.muted{color:#85909C}.empty{text-align:center;height:100px;color:#9AA7B4}.table-footer{justify-content:space-between;padding:14px 0;color:#9AA7B4;font-size:12px}.table-footer button{border:1px solid #38475A;border-radius:4px;width:28px;height:28px}.table-footer button:disabled{opacity:.35}.table-footer label{display:flex;align-items:center;gap:8px;margin-left:10px}a:focus-visible,button:focus-visible,input:focus-visible,select:focus-visible{outline:2px solid #6BA6FF;outline-offset:3px}@media(max-width:1150px){.page-heading{flex-direction:column}.heading-actions{flex-wrap:wrap}}@media(max-width:700px){.blockchains-page{padding:16px}.list-toolbar,.table-footer{align-items:flex-start;flex-direction:column}.toolbar-actions,.filter-panel,.table-footer>div{flex-wrap:wrap}.mode-group small{display:block;margin:3px 0 5px}.mode-group th{white-space:normal}}
</style>
