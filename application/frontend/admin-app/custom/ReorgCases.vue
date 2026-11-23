<template>
  <component :is="embedded ? 'section' : 'main'" class="reorg-page p-6 text-consoleText">
    <LiveUpdates :topics="['cases']" @change="refresh" />
    <PageHeader v-if="!embedded" title="Reorgs">
      <template #actions><button v-if="mayRead" class="reorg-button" type="button" :disabled="loading" @click="load(false)">Refresh</button></template>
    </PageHeader>
    <p v-if="!mayRead" class="text-sm text-consoleTextDim" role="status">Ask an administrator for access.</p>
    <div v-else class="reorg-layout">
      <section class="min-w-0 overflow-hidden rounded-md border border-consoleLine bg-consoleSurface" aria-label="Cases" :aria-busy="loading">
        <label v-if="mayFilter" class="flex items-center gap-3 border-b border-consoleLine px-3.5 py-2 text-xs text-consoleTextDim">Show<select v-model="status" class="reorg-input flex-1 text-consoleText" :disabled="loading" @change="load(false)"><option value="">All cases</option><option value="open">Watching</option><option value="operator_attention">Needs an operator</option><option value="reappeared">Reappeared on chain</option><option value="resolved">Resolved</option></select></label>
        <p v-if="total !== null && rows.length" class="border-b border-consoleLine px-3.5 py-2 text-xs text-consoleTextDim">{{ total }} {{ total === 1 ? 'case' : 'cases' }}</p>
        <p v-if="error" class="p-4 text-sm text-consoleNegative" role="alert">{{ error }} <button type="button" class="underline" @click="load(false)">Retry</button></p>
        <p v-if="loading && !rows.length" class="p-4 text-sm text-consoleTextDim" role="status">Reading cases…</p>
        <p v-else-if="!rows.length && !error" class="p-4 text-sm text-consoleTextDim">{{ status ? 'No cases match this filter.' : 'No reorg cases.' }}</p>
        <button v-for="row in rows" :key="String(row.id)" class="reorg-case block w-full border-b border-consoleLine px-3.5 py-3 text-left hover:bg-consoleRaised" :class="selected?.id === row.id ? ['bg-consoleRaised', state(row).rule] : 'border-l-[3px] border-l-transparent'" type="button" :aria-pressed="selected?.id === row.id" @click="select(row)">
          <span class="flex items-center justify-between gap-2"><span class="text-[13px] font-semibold">{{ labelOf(row.blockchain_id) }}</span><span class="console-figure text-xs text-consoleTextFaint">{{ shortId(row.id) }}</span></span>
          <span class="mt-2 flex flex-wrap items-center justify-between gap-2"><span><span class="console-figure text-[15px] font-semibold">{{ payoutFor(row) ? amount(payoutFor(row)) : `Payout ${shortId(foreignKeyOf(row, 'withdrawal_id'))}` }}</span><span v-if="payoutFor(row)?._asset_symbol" class="ml-1.5 text-xs text-consoleTextDim">{{ payoutFor(row)?._asset_symbol }}</span></span><span class="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-xs font-semibold" :class="state(row).pill"><span aria-hidden="true" class="h-[5px] w-[5px] rounded-full" :class="state(row).dot"></span>{{ state(row).label }}</span></span>
          <span class="mt-2 block text-xs leading-relaxed text-consoleTextDim">{{ summary(row) }}</span>
        </button>
        <div v-if="hasMore" class="p-3.5"><button class="reorg-button" type="button" :disabled="loading" @click="load(true)">{{ loading ? 'Reading…' : 'Load older' }}</button></div>
      </section>

      <section v-if="selected" class="min-w-0" aria-labelledby="case-title" :aria-busy="detailLoading">
        <header class="mb-4 flex flex-wrap items-start justify-between gap-3">
          <div class="min-w-0"><h2 id="case-title" class="text-xl font-semibold tracking-tight">{{ caseTitle }}</h2><p class="mt-1 text-[13px] leading-relaxed text-consoleTextDim">{{ labelOf(selected.blockchain_id) }} · opened {{ date(selected.detected_at) }}<template v-if="payoutHref"> · <a :href="payoutHref" class="text-consoleLink hover:underline">payout {{ shortId(foreignKeyOf(selected, 'withdrawal_id')) }}</a></template></p></div>
          <a v-if="mayShow" class="reorg-button shrink-0" :href="recordHref">Full record</a>
        </header>
        <p v-if="!mayShow" class="rounded-md border border-consoleLine bg-consoleSurface p-4 text-sm text-consoleTextDim">Your role cannot open cases.</p>
        <p v-else-if="detailLoading" role="status" class="p-4 text-sm text-consoleTextDim">Reading case…</p>
        <p v-else-if="detailError" role="alert" class="rounded-md border border-pillNegativeEdge bg-pillNegativeFill p-4 text-sm text-consoleNegative">{{ detailError }} <button type="button" class="underline" @click="select(selected)">Retry</button></p>
        <template v-else-if="detail">
          <section class="mb-3.5 rounded-md border border-consoleLineStrong bg-consoleSurface px-[18px] py-4" :class="state(detail).rule" aria-labelledby="case-reason">
            <div class="flex flex-wrap items-center justify-between gap-2"><h3 id="case-reason" class="text-xs font-semibold uppercase tracking-wider" :class="state(detail).text">Why it opened</h3><span class="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-xs font-semibold" :class="state(detail).pill"><span aria-hidden="true" class="h-[5px] w-[5px] rounded-full" :class="state(detail).dot"></span>{{ state(detail).label }}</span></div>
            <p class="mt-2 text-[17px] font-semibold leading-snug">Block {{ detail.former_inclusion_position ?? '(not recorded)' }} was replaced; the transaction dropped out.</p>
            <p class="mt-2 text-[13px] text-consoleTextDim">{{ explanation(detail) }}</p>
          </section>
          <div class="reorg-evidence mb-3.5">
            <section class="rounded-md border border-consoleLine bg-consoleSurface p-4" aria-labelledby="chain-proof"><h3 id="chain-proof" class="mb-3 text-[15px] font-semibold">On chain</h3><dl class="reorg-fields"><div><dt>Transaction</dt><dd class="console-figure break-all">{{ detail.tx_hash || 'Not recorded' }}</dd></div><div><dt>Former block</dt><dd class="console-figure">{{ detail.former_inclusion_position ?? 'Not recorded' }}</dd></div><div><dt>Former block hash</dt><dd class="console-figure break-all">{{ detail.former_inclusion_block_hash || 'Not recorded' }}</dd></div><div><dt>Seen again</dt><dd :class="detail.reappeared_at ? TONES.positive.text : TONES.warning.text">{{ detail.reappeared_at ? date(detail.reappeared_at) : 'Not yet' }}</dd></div></dl></section>
            <section class="rounded-md border border-consoleLine bg-consoleSurface p-4" aria-labelledby="ledger-proof"><h3 id="ledger-proof" class="mb-3 text-[15px] font-semibold">In the ledger</h3><dl class="reorg-fields"><div><dt>Payout was</dt><dd>{{ words(detail.former_withdrawal_status) }}</dd></div><div><dt>Transaction was</dt><dd>{{ words(detail.former_transaction_state) }}</dd></div><template v-if="selectedPayout"><div><dt>Payout is now</dt><dd>{{ words(selectedPayout.status) }}</dd></div><div><dt>Amount</dt><dd class="console-figure">{{ amount(selectedPayout) }}</dd></div><div><dt>Destination</dt><dd class="break-all">{{ can(core.adminUser, 'field:withdrawals.destination_address') ? selectedPayout.destination_address || 'Not recorded' : 'Withheld' }}</dd></div></template><div v-else><dt>Current payout</dt><dd>{{ payoutError || 'See the payout.' }}</dd></div></dl></section>
          </div>
          <section class="rounded-md border border-consoleLine bg-consoleSurface p-4" aria-labelledby="case-timeline"><h3 id="case-timeline" class="mb-3 text-[15px] font-semibold">Timeline</h3><ol class="space-y-3"><li v-for="event in timeline" :key="event.label" class="reorg-timeline"><time class="console-figure text-xs text-consoleTextDim">{{ date(event.at) }}</time><p class="text-[13px] leading-relaxed">{{ event.label }}</p></li></ol><a v-if="auditHref" :href="auditHref" class="mt-4 inline-block text-[13px] text-consoleLink hover:underline">Audit event →</a></section>
        </template>
      </section>
      <section v-else-if="rows.length" class="flex min-h-[240px] items-center justify-center rounded-md border border-dashed border-consoleLineStrong px-6 text-sm text-consoleTextDim">Select a case.</section>
    </div>
  </component>
</template>

<script setup lang="ts">
// Embedded in Cases, whose top bar names the page: no header, and not the page's main.
defineProps<{ embedded?: boolean }>();
import { computed, onMounted, ref } from 'vue';
import { callAdminForthApi } from '@/utils';
import { useCoreStore } from '@/stores/core';
import { can } from './can';
import { CONSOLE_BASE_URL } from './consoleUrl';
import { formatConsoleDateTime } from './consoleDate';
import { foreignKeyOf, shortAddress } from './addressDisplay';
import { TONES, type ConsoleTone } from './consoleTone';
import { formatAssetAmount } from './exactDecimal';
import PageHeader from './PageHeader.vue';
import LiveUpdates from './LiveUpdates.vue';

type Row = Record<string, unknown>;
const resourceId = 'outbound_canonical_reorg_cases';
const core = useCoreStore();
const mayRead = computed(() => can(core.adminUser, `${resourceId}:list`));
const mayShow = computed(() => can(core.adminUser, `${resourceId}:show`));
const mayFilter = computed(() => can(core.adminUser, `${resourceId}:filter`));
const rows = ref<Row[]>([]);
const payouts = ref<Record<string, Row>>({});
const total = ref<number | null>(null);
const loading = ref(false);
const error = ref('');
const status = ref('');
const selected = ref<Row | null>(null);
const detail = ref<Row | null>(null);
const detailLoading = ref(false);
const detailError = ref('');
const payoutError = ref('');
const selectedPayout = ref<Row | null>(null);
let detailRequest = 0;
const hasMore = computed(() => total.value !== null && rows.value.length < total.value);
const shortId = (value: unknown) => String(value || '—').slice(0, 8);
const date = (value: unknown) => formatConsoleDateTime(value) || 'Not recorded';
const words = (value: unknown) => { const word = String(value || 'Not recorded').replaceAll('_', ' '); return word.charAt(0).toUpperCase() + word.slice(1); };
const labelOf = (value: unknown) => value && typeof value === 'object' && 'label' in value ? String(value.label) : String(value || 'Network not recorded');
const payoutFor = (row: Row) => payouts.value[foreignKeyOf(row, 'withdrawal_id') || ''];
const amount = (payout: Row | undefined) => payout?.amount == null ? 'Not recorded' : formatAssetAmount(payout.amount).text;
const recordHref = computed(() => `${CONSOLE_BASE_URL}/resource/${resourceId}/show/${encodeURIComponent(String(selected.value?.id))}`);
const payoutHref = computed(() => selected.value && can(core.adminUser, 'withdrawals:show') ? `${CONSOLE_BASE_URL}/resource/withdrawals/show/${encodeURIComponent(foreignKeyOf(selected.value, 'withdrawal_id') || '')}` : null);
const auditHref = computed(() => detail.value?.audit_event_id && can(core.adminUser, 'audit_events:show') ? `${CONSOLE_BASE_URL}/resource/audit_events/show/${encodeURIComponent(String(detail.value.audit_event_id))}` : null);
const caseTitle = computed(() => {
  const payout = selectedPayout.value;
  let name = payout?.amount && payout?._asset_symbol ? `${amount(payout)} ${payout._asset_symbol}` : `Payout ${shortId(foreignKeyOf(selected.value, 'withdrawal_id'))}`;
  if (payout?.destination_address && can(core.adminUser, 'field:withdrawals.destination_address')) name += ` to ${shortAddress(payout.destination_address)}`;
  const status = detail.value?.status ?? selected.value?.status;
  return `${name} ${status === 'resolved' ? 'regained its proof' : status === 'reappeared' ? 'has reappeared on chain' : 'lost its proof'}`;
});
function state(row: Row) {
  const states: Record<string, { label: string; tone: ConsoleTone }> = { open: { label: 'Watching', tone: 'warning' }, operator_attention: { label: 'Needs an operator', tone: 'negative' }, reappeared: { label: 'Reappeared on chain', tone: 'warning' }, resolved: { label: 'Resolved', tone: 'positive' } };
  const entry = states[String(row.status)] || { label: words(row.status), tone: 'neutral' as ConsoleTone };
  return { label: entry.label, ...TONES[entry.tone] };
}
function summary(row: Row): string {
  if (row.resolved_at) return `Resolved ${date(row.resolved_at)}`;
  if (row.operator_attention_at) return `Escalated ${date(row.operator_attention_at)}`;
  if (row.reappeared_at) return `Reappeared ${date(row.reappeared_at)}`;
  return `Reorg ${date(row.detected_at)}`;
}
function explanation(row: Row): string {
  if (row.status === 'resolved') return 'Re-included; resolved.';
  if (row.status === 'reappeared') return 'Re-included; not yet resolved.';
  if (row.status === 'operator_attention') return 'Needs an operator.';
  return 'Waiting for re-inclusion.';
}
const timeline = computed(() => detail.value ? [
  { at: detail.value.detected_at, label: 'Reorg detected.' },
  { at: detail.value.reappeared_at, label: 'Reappeared on chain.' },
  { at: detail.value.operator_attention_at, label: 'Escalated to an operator.' },
  { at: detail.value.resolved_at, label: 'Resolved.' },
].filter(event => event.at).sort((a, b) => new Date(String(a.at)).getTime() - new Date(String(b.at)).getTime()) : []);
async function read(resource: string, source: 'list' | 'show', filters: unknown[], limit: number, offset = 0, sort: unknown[] = []) {
  const response = await callAdminForthApi({ path: '/get_resource_data', method: 'POST', body: { source, resourceId: resource, filters, sort, limit, offset } });
  if (!response || response.error || !Array.isArray(response.data)) throw new Error(response?.error || 'Cases unavailable.');
  return response;
}
// Reads run one at a time, so a signal's answer never lands over a newer query; signals that wait share one read.
let reads = Promise.resolve();
let waiting = false;
// Payouts before rows, so a new row never shows a placeholder.
async function readCases(offset: number, limit: number) {
  const response = await read(resourceId, 'list', status.value ? [{ field: 'status', operator: 'eq', value: status.value }] : [], limit, offset, [{ field: 'detected_at', direction: 'desc' }, { field: 'id', direction: 'desc' }]);
  if (can(core.adminUser, 'withdrawals:list') && response.data.length) {
    try {
      const ids = response.data.map((row: Row) => foreignKeyOf(row, 'withdrawal_id')).filter(Boolean);
      const answer = await read('withdrawals', 'list', [{ field: 'id', operator: 'in', value: ids }], ids.length);
      for (const row of answer.data) payouts.value[String(row.id)] = row;
    } catch { /* Case evidence remains readable if its related payout cannot be loaded. */ }
  }
  return response;
}
function show(next: Row[], answered: unknown) {
  // New cases shift every offset, so an older page can repeat a case already shown.
  rows.value = [...new Map(next.map((row) => [String(row.id), row] as const)).values()];
  total.value = typeof answered === 'number' ? answered : rows.value.length;
  if (!selected.value && rows.value.length) void select(rows.value[0]);
}
function load(append: boolean) {
  if (!mayRead.value || loading.value) return;
  loading.value = true;
  reads = reads.then(async () => {
    error.value = '';
    if (!append) { rows.value = []; total.value = null; selected.value = null; detail.value = null; detailRequest++; }
    try {
      const response = await readCases(rows.value.length, 20);
      show([...rows.value, ...response.data], response.total);
    } catch (cause) { error.value = cause instanceof Error ? cause.message : 'Cases unavailable.'; }
    finally { loading.value = false; }
  });
}
// A signal re-reads the loaded cases from the top; the selected case stays open and its detail is re-read in place.
function refresh() {
  if (!mayRead.value || waiting) return;
  waiting = true;
  reads = reads.then(async () => {
    waiting = false;
    const open = selected.value;
    try {
      const response = await readCases(0, Math.max(20, rows.value.length));
      show(response.data, response.total);
      error.value = '';
    } catch (cause) {
      console.error(`reorg cases refresh failed: ${cause instanceof Error ? cause.message : String(cause)}`);
      return;
    }
    // A case picked while this read ran is newer than it.
    if (!open || selected.value?.id !== open.id) return;
    selected.value = rows.value.find((row) => row.id === open.id) ?? open;
    await refreshDetail(selected.value);
  });
}
// No "Reading case…": the open detail stays on screen, and keeps its last good answer if a read fails.
async function refreshDetail(row: Row) {
  if (!mayShow.value) return;
  const request = detailRequest;
  const [found, payout] = await Promise.allSettled([
    read(resourceId, 'show', [{ field: 'id', operator: 'eq', value: row.id }], 1),
    can(core.adminUser, 'withdrawals:show') && read('withdrawals', 'show', [{ field: 'id', operator: 'eq', value: foreignKeyOf(row, 'withdrawal_id') }], 1),
  ]);
  if (request !== detailRequest) return;
  if (found.status === 'fulfilled' && found.value.data[0]) { detail.value = found.value.data[0]; detailError.value = ''; }
  if (payout.status === 'fulfilled' && payout.value) { selectedPayout.value = payout.value.data[0] || null; payoutError.value = ''; }
}
async function select(row: Row) {
  const request = ++detailRequest;
  selected.value = row; detail.value = null; selectedPayout.value = null; detailError.value = ''; payoutError.value = '';
  if (!mayShow.value) return;
  detailLoading.value = true;
  try {
    const response = await read(resourceId, 'show', [{ field: 'id', operator: 'eq', value: row.id }], 1);
    if (request !== detailRequest) return;
    if (!response.data[0]) throw new Error('Case not found.');
    detail.value = response.data[0];
    if (can(core.adminUser, 'withdrawals:show')) {
      try {
        const answer = await read('withdrawals', 'show', [{ field: 'id', operator: 'eq', value: foreignKeyOf(row, 'withdrawal_id') }], 1);
        if (request === detailRequest) selectedPayout.value = answer.data[0] || null;
      } catch { if (request === detailRequest) payoutError.value = 'Payout unavailable.'; }
    }
  } catch (cause) { if (request === detailRequest) detailError.value = cause instanceof Error ? cause.message : 'Case unavailable.'; }
  finally { if (request === detailRequest) detailLoading.value = false; }
}
onMounted(() => load(false));
</script>

<style scoped>
.reorg-layout { display: grid; grid-template-columns: 320px minmax(0, 1fr); gap: 16px; align-items: start; }
.reorg-evidence { display: grid; grid-template-columns: 1.25fr 1fr; gap: 14px; }
.reorg-fields { display: flex; flex-direction: column; gap: 14px; }
.reorg-fields dt { @apply text-consoleTextDim; font-size: 12px; text-transform: uppercase; letter-spacing: .05em; }
.reorg-fields dd { margin-top: 4px; font-size: 14px; }
.reorg-input { @apply bg-consoleRaised border-consoleLineLoud; min-height: 32px; padding: 4px 8px; border-width: 1px; border-radius: 4px; font-size: 13px; }
.reorg-button { @apply border-consoleLineLoud; display: inline-flex; align-items: center; min-height: 32px; padding: 5px 12px; border-width: 1px; border-radius: 4px; font-size: 13px; }
.reorg-button:hover:not(:disabled) { @apply bg-consoleRaised; }
.reorg-button:disabled { opacity: .5; }
.reorg-timeline { display: grid; grid-template-columns: 145px minmax(0, 1fr); gap: 16px; }
@media (max-width: 1150px) { .reorg-layout { grid-template-columns: 280px minmax(0, 1fr); } .reorg-evidence { grid-template-columns: minmax(0, 1fr); } }
@media (max-width: 820px) { .reorg-layout { grid-template-columns: minmax(0, 1fr); } .reorg-timeline { grid-template-columns: minmax(0, 1fr); gap: 4px; } }
@media (max-width: 520px) { .reorg-page { padding: 16px; } }
</style>
