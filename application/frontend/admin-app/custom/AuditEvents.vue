<template>
  <main class="audit-page p-6 text-consoleText">
    <LiveUpdates :topics="['audit']" @change="refresh" />
    <PageHeader title="Audit log">
      <template #actions><button class="audit-button" type="button" :disabled="!rows.length || loading" @click="exportView">Export view</button></template>
    </PageHeader>
    <p v-if="!mayRead" role="status" class="text-sm text-consoleTextDim">Ask an administrator for access.</p>
    <div v-else :class="{ 'audit-layout': mayFilter }">
      <section id="audit-feed" class="min-w-0 overflow-hidden rounded-md border border-consoleLine bg-consoleSurface" aria-label="Audit event feed" :aria-busy="loading">
        <div class="border-b border-consoleLineStrong bg-consoleRaised px-3.5 py-2 text-xs text-consoleTextDim" role="status">{{ rows.length }}<template v-if="total !== null"> of {{ total }}</template> events</div>
        <p v-if="error" class="m-4 text-sm text-consoleNegative" role="alert">{{ error }} <button class="underline" type="button" @click="load(false)">Retry</button></p>
        <p v-if="loading && !rows.length" class="p-5 text-sm text-consoleTextDim" role="status">Loading…</p>
        <p v-else-if="!rows.length && !error" class="p-5 text-sm text-consoleTextDim">No events match.</p>
        <section v-for="group in groups" :key="group.day" :aria-label="group.day">
          <h2 class="border-b border-consoleLine bg-consoleRaised px-3.5 py-2 text-xs font-semibold uppercase tracking-wider text-consoleTextDim">{{ group.day }}</h2>
          <article v-for="row in group.rows" :key="String(row.id)" class="audit-event border-b border-consoleLine px-3.5 py-2.5">
            <time :datetime="String(row.occurred_at)" class="console-figure pt-0.5 text-xs text-consoleTextDim">{{ timeOf(row.occurred_at) }}</time>
            <svg class="mt-0.5 h-4 w-4" :class="eventTone(row)" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="M4 2.5h8v11H4zM6 6h4M6 9h4" /></svg>
            <div class="min-w-0">
              <a v-if="mayShow" :href="showHref(row)" :title="String(row.action)" class="text-[13px] font-semibold hover:underline">{{ auditSentence(row) }}</a><p v-else :title="String(row.action)" class="text-[13px] font-semibold">{{ auditSentence(row) }}</p>
              <p class="mt-1 break-words text-xs leading-5 text-consoleTextDim">{{ row.actor_id || '—' }} · {{ String(row.target_type || 'record').replaceAll('_', ' ') }} <a v-if="targetHref(row)" :href="targetHref(row)!" class="text-consoleLink hover:underline">{{ shortId(row.target_id) }}</a><span v-else>{{ shortId(row.target_id) }}</span></p>
            </div>
          </article>
        </section>
        <footer v-if="hasMore" class="px-3.5 py-3"><button type="button" class="audit-button" :disabled="loading" @click="load(true)">{{ loading ? 'Loading…' : 'Load older events' }}</button></footer>
      </section>
      <aside v-if="mayFilter" class="audit-rail rounded-md border border-consoleLine bg-consoleSurface p-4" aria-labelledby="audit-filter-title">
        <form class="flex flex-col gap-4" @submit.prevent="load(false)">
          <h2 id="audit-filter-title" class="text-[15px] font-semibold">Filters</h2>
          <label class="audit-label">Find<input v-model="filters.find" class="audit-input" type="search" placeholder="Action, actor or record ID" /></label>
          <label class="audit-label">Who<select v-model="filters.who" class="audit-input"><option value="">Anyone</option><option value="people">People</option><option value="automation">Automation</option><option v-for="actor in actors" :key="actor" :value="actor">{{ actor }}</option></select></label>
          <label class="audit-label">What happened<select v-model="filters.what" class="audit-input"><option value="">Anything</option><option v-for="(group, id) in ACTION_GROUPS" :key="id" :value="id">{{ group.label }}</option></select></label>
          <fieldset class="space-y-2"><legend class="audit-label mb-2">When<InfoTip :text="`Dates in ${timezone}.`" /></legend><label class="audit-label">From<input v-model="filters.from" class="audit-input" type="date" :max="filters.to || undefined" /></label><label class="audit-label">To<input v-model="filters.to" class="audit-input" type="date" :min="filters.from || undefined" /></label></fieldset>
          <button class="audit-button" type="submit" :disabled="loading">Apply filters</button>
          <button class="audit-button" type="button" :disabled="loading" @click="clearFilters">Clear filters</button>
        </form>
      </aside>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { callAdminForthApi } from "@/utils";
import { useCoreStore } from "@/stores/core";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { ACTION_GROUPS, auditDay, auditFilters, auditSentence, type AuditFilters, type AuditRow } from "./auditEvents";
import PageHeader from "./PageHeader.vue";
import InfoTip from "./InfoTip.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { TONES } from "./consoleTone";

const core = useCoreStore();
const mayRead = computed(() => can(core.adminUser, "audit_events:list"));
const mayShow = computed(() => can(core.adminUser, "audit_events:show"));
const mayFilter = computed(() => can(core.adminUser, "audit_events:filter"));
const rows = ref<AuditRow[]>([]);
const total = ref<number | null>(null);
const loading = ref(false);
const error = ref("");
const blankFilters = (): AuditFilters => ({ find: "", who: "", what: "", from: "", to: "" });
const filters = ref(blankFilters());
let appliedFilters = blankFilters();
const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
const actors = ref<string[]>([]);
const hasMore = computed(() => total.value !== null && rows.value.length < total.value);
const groups = computed(() => {
  const result: { day: string; rows: AuditRow[] }[] = [];
  for (const row of rows.value) {
    const day = auditDay(row.occurred_at);
    if (result.at(-1)?.day !== day) result.push({ day, rows: [] });
    result.at(-1)!.rows.push(row);
  }
  return result;
});
const shortId = (value: unknown) => String(value || '—').slice(0, 8);
const showHref = (row: AuditRow) => `${CONSOLE_BASE_URL}/resource/audit_events/show/${encodeURIComponent(String(row.id))}`;
const targetResources: Record<string, string> = { withdrawal: "withdrawals", blockchain: "blockchains", wallet: "wallets", deposit_wallet: "deposit_wallets", admin_role: "admin_roles", role: "admin_roles", admin_user: "admin_users", user: "admin_users", chain_sync_checkpoint: "chain_sync_checkpoints", chain_transaction: "chain_transactions", outbound_reconciliation_case: "outbound_reconciliation_cases" };
function targetHref(row: AuditRow): string | undefined {
  // Console payout intent names its idempotency key, before a withdrawal exists.
  if (row.action === 'admin_console.withdrawals.create') return undefined;
  const resource = targetResources[String(row.target_type)];
  return resource && row.target_id && can(core.adminUser, `${resource}:show`) ? `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(String(row.target_id))}` : undefined;
}
function timeOf(value: unknown): string {
  const at = new Date(String(value));
  return Number.isNaN(at.getTime()) ? '—' : at.toLocaleTimeString('en-GB', { hour12: false });
}
function eventTone(row: AuditRow): string {
  const action = String(row.action);
  return /halt|reorg_detected|exhausted/.test(action) ? TONES.negative.text : /resolved/.test(action) ? TONES.positive.text : TONES.neutral.text;
}
// Reads run one at a time, so a signal's answer never lands over a newer query; signals that wait share one read.
let reads = Promise.resolve();
let waiting = false;
async function read(offset: number, limit: number) {
  const response = await callAdminForthApi({ path: '/get_resource_data', method: 'POST', body: { source: 'list', resourceId: 'audit_events', filters: auditFilters(appliedFilters), sort: [{ field: 'occurred_at', direction: 'desc' }, { field: 'id', direction: 'desc' }], limit, offset } });
  if (!response || response.error || !Array.isArray(response.data)) throw new Error(response?.error || 'Audit events are unavailable.');
  return response;
}
function show(next: AuditRow[], answered: unknown) {
  // New events shift every offset, so an older page can repeat an event already shown.
  rows.value = [...new Map(next.map((row) => [String(row.id), row] as const)).values()];
  total.value = typeof answered === 'number' ? answered : rows.value.length;
  actors.value = [...new Set([...actors.value, ...next.map((row) => String(row.actor_id || '')).filter(Boolean)])].sort();
}
function load(append: boolean) {
  if (!mayRead.value || loading.value) return;
  if (!append && filters.value.from && filters.value.to && filters.value.from > filters.value.to) { error.value = 'The end date must be on or after the start date.'; return; }
  loading.value = true;
  reads = reads.then(async () => {
    error.value = '';
    if (!append) { appliedFilters = { ...filters.value }; rows.value = []; total.value = null; }
    try {
      const response = await read(rows.value.length, 20);
      show([...rows.value, ...response.data], response.total);
    } catch (cause) { error.value = cause instanceof Error ? cause.message : 'Audit events are unavailable.'; }
    finally { loading.value = false; }
  });
}
// A signal re-reads the loaded window from the top: new events appear above, and the filters and older pages stay.
function refresh() {
  if (!mayRead.value || waiting) return;
  waiting = true;
  reads = reads.then(async () => {
    waiting = false;
    try {
      const response = await read(0, Math.max(20, rows.value.length));
      show(response.data, response.total);
      error.value = '';
    } catch (cause) { console.error(`audit log refresh failed: ${cause instanceof Error ? cause.message : String(cause)}`); }
  });
}
function clearFilters() { filters.value = blankFilters(); void load(false); }
function exportView() {
  const fields = ['id', 'occurred_at', 'actor_type', 'actor_id', 'action', 'target_type', 'target_id'];
  const data = rows.value.map(row => Object.fromEntries(fields.map(field => [field, row[field]])));
  const url = URL.createObjectURL(new Blob([JSON.stringify({ exported_at: new Date().toISOString(), filters: appliedFilters, loaded_events: data.length, total_matching: total.value, events: data }, null, 2)], { type: 'application/json' }));
  const link = document.createElement('a'); link.href = url; link.download = 'fiatless-audit-view.json'; link.click(); URL.revokeObjectURL(url);
}
onMounted(() => load(false));
</script>

<style scoped>
.audit-layout { display: grid; grid-template-columns: minmax(0, 1fr) 270px; gap: 16px; align-items: start; }
.audit-event { display: grid; grid-template-columns: 58px 16px minmax(0, 1fr); gap: 12px; }
.audit-label { display: flex; flex-direction: column; gap: 6px; font-size: 12px; font-weight: 500; }
.audit-input { @apply bg-consoleRaised border-consoleLineLoud; width: 100%; min-height: 34px; padding: 5px 10px; border-width: 1px; border-radius: 4px; color: inherit; font-size: 13px; }
.audit-button { @apply border-consoleLineLoud; min-height: 32px; padding: 5px 12px; border-width: 1px; border-radius: 4px; font-size: 13px; }
.audit-button:hover:not(:disabled) { @apply bg-consoleRaised; }
.audit-button:disabled { opacity: .5; cursor: default; }
@media (max-width: 900px) { .audit-layout { grid-template-columns: minmax(0, 1fr); } .audit-rail { grid-row: 1; } .audit-rail form { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); } }
@media (max-width: 520px) { .audit-page { padding: 16px; } .audit-rail form { display: flex; } .audit-event { grid-template-columns: 54px minmax(0, 1fr); gap: 8px; } .audit-event > svg { display: none; } }
</style>
