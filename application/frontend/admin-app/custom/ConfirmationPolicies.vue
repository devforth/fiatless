<template>
  <main class="policy-page p-6 text-consoleText" :aria-busy="loading">
    <header class="mb-5 flex flex-wrap items-start justify-between gap-4">
      <div><h1 class="text-xl font-semibold">{{ selectedNetwork ? `${networkLabel(selectedNetwork)} — confirmation policy` : 'Confirmation Policies' }}</h1><p class="mt-2 max-w-[76ch] text-sm leading-6 text-consoleTextDim">The active rule determines when a deposit is confirmed. Changing it creates a new version; existing transactions keep their original rule.</p></div>
      <div class="flex flex-wrap items-center gap-2"><a v-if="selectedId && mayList" :href="listHref" class="policy-button">← All policies</a><button v-if="mayRead" type="button" class="policy-button" :disabled="loading" @click="load">{{ loading ? 'Reading…' : 'Refresh' }}</button></div>
    </header>
    <p v-if="!mayRead" class="text-sm text-consoleTextDim">Your role cannot read confirmation policies.</p>
    <p v-for="message in errors" :key="message" role="alert" class="mb-3 text-sm text-consoleNegative">{{ message }}</p>
    <p v-if="loading && !networks.length" class="mb-4 text-sm text-consoleTextDim" role="status">Reading network rules…</p>
    <section v-if="selectedNetwork" class="mb-4 overflow-hidden rounded-md border border-consoleLineStrong bg-consoleSurface" aria-labelledby="active-rule-heading">
      <div class="flex flex-wrap items-start justify-between gap-4 px-5 pt-4">
        <div><h2 id="active-rule-heading" class="text-base font-semibold">{{ selectedHead ? 'Active rule' : headsLoaded ? 'No active policy' : 'Rule unavailable' }}</h2><p class="mt-1 text-sm leading-6 text-consoleTextDim">What this network requires before a deposit is confirmed.</p></div>
        <span v-if="mayConfigure" class="inline-flex">
          <Dialog header="Change the confirmation rule" class="w-[calc(100vw-2rem)] max-w-[520px]" :buttons="dialogButtons" :close-by-click-outside="false">
            <template #trigger><Button variant="secondary" :disabled="loading" @click="openDialog">Change the rule…</Button></template>
            <div class="space-y-4 text-sm text-consoleText">
              <p>{{ networkLabel(selectedNetwork) }} currently requires <strong>{{ selectedPolicy?.required_confirmation_count }}</strong> confirmations. This change creates version {{ (selectedPolicy?.version || 0) + 1 }}.</p>
              <label class="block font-medium">Required confirmations<Input v-model="nextCount" class="mt-1 w-full" type="number" :min="1" :max="1000" /></label>
              <label class="block font-medium">Why<Input v-model="reason" class="mt-1 w-full" placeholder="Recorded against this version, permanently" /></label>
              <p class="text-consoleTextDim">Transactions already detected keep the policy version they were detected under.</p>
              <p v-if="lowering" role="alert" class="rounded border border-pillWarningEdge bg-pillWarningFill p-3 text-consoleWarning">Lowering the bar credits deposits on less finality. A reorg can still take back money released under the lower rule.</p>
              <p v-if="submitError" role="alert" class="text-consoleNegative">{{ submitError }}</p>
            </div>
          </Dialog>
        </span>
      </div>
      <div v-if="selectedHead" class="flex flex-wrap items-center gap-x-6 gap-y-4 px-5 py-5">
        <div class="flex items-baseline gap-2"><span class="font-mono text-[30px] font-semibold leading-none">{{ selectedPolicy ? selectedPolicy.required_confirmation_count ?? selectedPolicy.target_phase : '—' }}</span><span class="text-sm text-consoleTextDim">{{ selectedPolicy ? selectedPolicy.mode === 'count' ? 'confirmations' : `target phase (${selectedPolicy.mode})` : 'rule unavailable' }}</span></div>
        <div class="flex flex-wrap items-center gap-2 sm:border-l sm:border-consoleLineStrong sm:pl-6"><a v-if="can(user, 'blockchains:show')" :href="networkHref(selectedNetwork.id)" class="policy-link text-sm font-semibold">{{ networkLabel(selectedNetwork) }}</a><span v-else class="text-sm font-semibold">{{ networkLabel(selectedNetwork) }}</span><span class="policy-pill border-pillNeutralEdge bg-pillNeutralFill text-consoleTextDim">{{ mode(selectedNetwork) }}</span><span class="policy-pill border-pillPositiveEdge bg-pillPositiveFill text-consolePositive">● Version {{ selectedHead.policy_version }} · active</span></div>
        <p class="max-w-[62ch] text-sm leading-6 text-consoleTextDim">Changing the rule creates version {{ Number(selectedHead.policy_version) + 1 }}. Version {{ selectedHead.policy_version }} remains on record with its activation reason.</p>
      </div>
      <p v-else-if="headsLoaded" class="px-5 py-5 text-sm text-consoleTextDim">No deposit on this network can be credited until a rule exists. Version 1 is created when this network is provisioned.</p>
      <p v-else class="px-5 py-5 text-sm text-consoleTextDim">The active policy has not been read.</p>
      <section v-if="selectedHead" class="border-t border-consoleLine bg-consolePage px-5 py-5" aria-labelledby="policy-activation-heading">
        <h3 id="policy-activation-heading" class="mb-4 text-sm font-semibold">Activation details</h3>
        <dl class="grid gap-x-8 gap-y-5 text-sm sm:grid-cols-2">
          <div><dt>Activated by</dt><dd class="break-words">{{ selectedHead.activated_by || 'Not recorded' }}</dd></div>
          <div><dt>Activated at</dt><dd>{{ date(selectedHead.activated_at) }}</dd></div>
          <div class="sm:col-span-2"><dt>Activation reason</dt><dd class="max-w-[80ch] whitespace-pre-wrap break-words leading-6">{{ selectedHead.activation_reason || 'No reason recorded' }}</dd></div>
          <div class="sm:col-span-2"><dt>Policy ID</dt><dd class="flex flex-wrap items-center gap-3"><code class="break-all text-[13px]">{{ selectedHead.policy_id }}</code><button type="button" class="policy-button" aria-label="Copy the policy ID" @click="copy(selectedHead.policy_id)">Copy ID</button></dd></div>
        </dl>
      </section>
    </section>
    <p v-else-if="selectedId && !loading && mayRead" class="mb-4 text-sm text-consoleTextDim">This network is unavailable to your role or no longer exists.</p>
    <section v-if="mayList && !selectedId" class="overflow-hidden rounded-md border border-consoleLineStrong bg-consoleSurface" aria-labelledby="all-policies-heading">
      <header class="flex flex-wrap items-baseline gap-3 border-b border-consoleLine px-4 py-3"><h2 id="all-policies-heading" class="text-[15px] font-semibold">Every network’s rule</h2><span class="text-xs text-consoleTextDim">Sorted by network, A to Z — the same order every load.</span><span class="ml-auto text-xs text-consoleTextDim">{{ networks.length }} networks · {{ activeNetworks.length }} with a rule</span></header>
      <p v-if="!can(user, 'blockchains:list')" class="border-b border-consoleLine px-4 py-3 text-xs text-consoleTextDim">Only runtime networks and policy heads are visible to your role. The complete network catalog requires permission to list blockchains.</p>
      <div class="overflow-x-auto"><table class="w-full min-w-[780px] text-left text-[13px]">
        <thead class="bg-consoleRaised text-xs uppercase tracking-wide text-consoleTextDim"><tr><th scope="col">Network <span class="text-consoleLink" aria-hidden="true">↑</span></th><th scope="col">Mode</th><th scope="col" class="text-right">Confirmations</th><th scope="col">Activated by</th><th scope="col" class="text-right">Activated at</th></tr></thead>
        <tbody>
          <tr class="bg-consolePage"><th colspan="5" scope="rowgroup" class="group-label"><span class="font-semibold uppercase tracking-wider text-consoleTextDim">Active policy</span><span class="ml-3 font-normal text-consoleTextFaint">{{ activeNetworks.length }} networks — one immutable head row each</span></th></tr>
          <tr v-for="network in activeNetworks" :key="network.id" :class="selectedId === network.id ? 'bg-consoleSelected' : ''">
            <td><div class="flex items-center gap-2"><img v-if="chainLogoSrc(network.logo_url)" :src="chainLogoSrc(network.logo_url)" alt="" class="h-[22px] w-[22px] object-contain"/><span v-else class="flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-full border border-consoleLineStrong bg-consoleRaised text-xs font-semibold" :class="chainHue(network.chain_code)" aria-hidden="true">{{ network.name.charAt(0) }}</span><a v-if="can(user, 'confirmation_policy_heads:show')" :href="policyHref(network.id)" class="policy-link font-semibold">{{ networkLabel(network) }}</a><span v-else class="font-semibold">{{ networkLabel(network) }}</span><span v-if="selectedId === network.id" class="text-xs text-consoleLink">you are here</span></div></td>
            <td><span class="policy-pill border-pillNeutralEdge bg-pillNeutralFill text-consoleTextDim">{{ mode(network) }}</span></td>
            <td class="text-right font-mono font-semibold">{{ ruleFor(network.id)?.required_confirmation_count ?? ruleFor(network.id)?.target_phase ?? 'unavailable' }}</td>
            <td class="font-mono text-xs text-consoleTextDim">{{ headFor(network.id)?.activated_by || '—' }}</td>
            <td class="text-right text-xs text-consoleTextDim">{{ date(headFor(network.id)?.activated_at) }}</td>
          </tr>
          <tr v-if="!activeNetworks.length && !loading && headsLoaded"><td colspan="5" class="text-consoleTextDim">No active policy is recorded.</td></tr>
          <tr class="bg-consolePage"><th colspan="5" scope="rowgroup" class="group-label"><span class="font-semibold uppercase tracking-wider text-consoleTextDim">No active policy</span><span class="ml-3 font-normal text-consoleTextFaint">{{ missingNetworks.length }} of the {{ networks.length }} known networks</span></th></tr>
          <tr v-for="network in missingNetworks" :key="network.id">
            <td><div class="flex items-center gap-2"><img v-if="chainLogoSrc(network.logo_url)" :src="chainLogoSrc(network.logo_url)" alt="" class="h-[22px] w-[22px] object-contain"/><span v-else class="flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-full border border-consoleLineStrong bg-consoleRaised text-xs font-semibold" :class="chainHue(network.chain_code)" aria-hidden="true">{{ network.name.charAt(0) }}</span><a v-if="can(user, 'blockchains:show')" :href="networkHref(network.id)" class="policy-link font-medium">{{ networkLabel(network) }}</a><span v-else>{{ networkLabel(network) }}</span></div></td>
            <td><span class="policy-pill border-pillNeutralEdge bg-pillNeutralFill text-consoleTextDim">{{ mode(network) }}</span></td>
            <td class="text-right text-consoleTextFaint">none set</td>
            <td colspan="2"><p class="text-xs text-consoleTextDim">No deposit on this network can be credited until a rule exists.</p><p class="mt-1 text-xs text-consoleTextFaint">Version 1 is created when this network is provisioned.</p></td>
          </tr>
          <tr v-if="!missingNetworks.length && !loading && headsLoaded"><td colspan="5" class="text-consoleTextDim">Every known network has an active policy.</td></tr>
        </tbody>
      </table></div>
    </section>
    <p class="mt-3 text-xs text-consoleTextDim" role="status">{{ notice }}</p>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import { useCoreStore } from '@/stores/core';
import { callAdminForthApi } from '@/utils';
import { Button, Dialog, Input } from '@/afcl';
import { can } from './can';
import { CONSOLE_BASE_URL } from './consoleUrl';
import { catalogResource, runtimeCatalog } from './catalogData';
import { type CatalogNetwork, networkLabel } from './coinDeployments';
import { foreignKeyOf } from './addressDisplay';
import { chainLogoSrc } from './chainLogo';
import { chainHue } from './chainHue';
import { formatConsoleDateTime } from './consoleDate';

type Policy = { id: string; version: number; mode: string; required_confirmation_count: number | null; target_phase: string | null };
type RuntimeNetwork = CatalogNetwork & { confirmation_policy: Policy | null };
type Head = Record<string, unknown> & { blockchain_id: string | { pk: string; label: string }; policy_id: string; policy_version: number; activated_by: string; activated_at: string; activation_reason: string };
const core = useCoreStore();
const route = useRoute();
const user = computed(() => core.adminUser);
const selectedId = computed(() => String(route.params.networkId || route.query.network || ''));
const mayList = computed(() => can(user.value, 'confirmation_policy_heads:list'));
const mayRead = computed(() => mayList.value || Boolean(selectedId.value && can(user.value, 'confirmation_policy_heads:show')));
const catalog = ref<CatalogNetwork[]>([]);
const runtime = ref<RuntimeNetwork[]>([]);
const heads = ref<Head[]>([]);
const headsLoaded = ref(false);
const loading = ref(false);
const errors = ref<string[]>([]);
const notice = ref('');
const listHref = `${CONSOLE_BASE_URL}/resource/confirmation_policy_heads`;
const policyHref = (id: string) => `${listHref}/show/${encodeURIComponent(id)}`;
const networkHref = (id: string) => `${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(id)}`;
const mode = (network: CatalogNetwork) => network.network === 'MAINNET' ? 'Mainnet' : network.network ? 'Testnet' : 'Unknown';
const date = (value: unknown) => formatConsoleDateTime(value) || '—';
const networks = computed(() => {
  const rows = new Map<string, CatalogNetwork>(runtime.value.map(network => [network.id, network]));
  for (const network of catalog.value) rows.set(network.id, { ...rows.get(network.id), ...network });
  for (const head of heads.value) {
    const id = foreignKeyOf(head, 'blockchain_id');
    if (id && !rows.has(id)) rows.set(id, { id, network: '', name: typeof head.blockchain_id === 'object' ? head.blockchain_id.label.replace(/^🔗\s*/, '') : id });
  }
  return [...rows.values()].sort((a, b) => networkLabel(a).localeCompare(networkLabel(b)));
});
const headFor = (id: string) => heads.value.find(head => foreignKeyOf(head, 'blockchain_id') === id);
const ruleFor = (id: string) => runtime.value.find(network => network.id === id)?.confirmation_policy;
const activeNetworks = computed(() => networks.value.filter(network => headFor(network.id)));
const missingNetworks = computed(() => headsLoaded.value ? networks.value.filter(network => !headFor(network.id)) : []);
const selectedNetwork = computed(() => networks.value.find(network => network.id === selectedId.value));
const selectedHead = computed(() => headFor(selectedId.value));
const selectedPolicy = computed(() => ruleFor(selectedId.value));
const mayConfigure = computed(() => Boolean(selectedHead.value && selectedPolicy.value?.mode === 'count' && can(user.value, 'custom:confirmation_policy.configure') && can(user.value, 'custom:reference.read')));
const nextCount = ref<number | string>('');
const reason = ref('');
const submitting = ref(false);
const submitError = ref('');
const lowering = computed(() => Number(nextCount.value) > 0 && Number(nextCount.value) < (selectedPolicy.value?.required_confirmation_count ?? 0));
const canSubmit = computed(() => mayConfigure.value && !submitting.value && reason.value.trim() !== '' && Number.isInteger(Number(nextCount.value)) && Number(nextCount.value) >= 1 && Number(nextCount.value) <= 1000 && Number(nextCount.value) !== selectedPolicy.value?.required_confirmation_count);
const dialogButtons = computed(() => [
  { label: `Activate version ${(selectedPolicy.value?.version || 0) + 1}`, options: { disabled: !canSubmit.value, loader: submitting.value }, onclick: (dialog: { hide: () => void }) => submit(dialog) },
  { label: 'Cancel', options: { variant: 'secondary', disabled: submitting.value }, onclick: (dialog: { hide: () => void }) => dialog.hide() },
]);
function openDialog() { nextCount.value = selectedPolicy.value?.required_confirmation_count ?? ''; reason.value = ''; submitError.value = ''; }
async function copy(value: string) { try { await navigator.clipboard.writeText(value); notice.value = 'Policy ID copied.'; } catch { notice.value = 'Could not copy the policy ID.'; } }
async function submit(dialog: { hide: () => void }) {
  if (!canSubmit.value) return;
  submitting.value = true;
  submitError.value = '';
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/blockchains/${encodeURIComponent(selectedId.value)}/confirmation-policy`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ required_confirmation_count: Number(nextCount.value), change_reason: reason.value.trim() }), signal: AbortSignal.timeout(15000) });
    const body = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(body.error || `The change was refused (${response.status}).`);
    dialog.hide();
    notice.value = `Version ${body.version} activated.`;
    await load();
  } catch (cause) { submitError.value = cause instanceof Error ? cause.message : 'The change could not be submitted.'; }
  finally { submitting.value = false; }
}
async function load() {
  if (!mayRead.value || loading.value) return;
  loading.value = true;
  errors.value = [];
  headsLoaded.value = false;
  const jobs: Promise<unknown>[] = [];
  if (mayList.value) jobs.push(catalogResource<Head>(callAdminForthApi, user.value, 'confirmation_policy_heads', 'blockchain_id').then(rows => { heads.value = rows; headsLoaded.value = true; }));
  else if (selectedId.value && can(user.value, 'confirmation_policy_heads:show')) jobs.push((async () => {
    const answer = await callAdminForthApi({ path: '/get_resource_data', method: 'POST', body: { source: 'show', resourceId: 'confirmation_policy_heads', filters: [{ field: 'blockchain_id', operator: 'eq', value: selectedId.value }], sort: [], limit: 1, offset: 0 } });
    if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error || 'The active policy could not be read.');
    heads.value = answer.data;
    headsLoaded.value = true;
  })());
  if (can(user.value, 'blockchains:list')) jobs.push(catalogResource<CatalogNetwork>(callAdminForthApi, user.value, 'blockchains', 'name').then(rows => { catalog.value = rows; }));
  if (can(user.value, 'custom:reference.read')) jobs.push(runtimeCatalog<RuntimeNetwork>(user.value, 'networks').then(rows => { runtime.value = rows; }));
  for (const result of await Promise.allSettled(jobs)) if (result.status === 'rejected') errors.value.push(result.reason instanceof Error ? result.reason.message : 'Some policies could not be read.');
  loading.value = false;
}
onMounted(load);
watch(selectedId, () => { if (!mayList.value) void load(); });
</script>

<style scoped>
th { padding: 9px 12px; font-weight: 600; }
td { padding: 8px 12px; border-top: 1px solid theme('colors.consoleLine'); }
.group-label { padding: 8px 16px; font-size: 12px; border-top: 1px solid theme('colors.consoleLineStrong'); }
.policy-pill { display: inline-flex; align-items: center; min-height: 22px; padding: 0 9px; border-width: 1px; border-radius: 999px; white-space: nowrap; font-size: 12px; }
.policy-button { display: inline-flex; align-items: center; min-height: 32px; padding: 0 12px; border: 1px solid theme('colors.consoleLineLoud'); border-radius: 4px; background: theme('colors.consoleRaised'); font-size: 13px; }
.policy-button:disabled { opacity: .45; }
.policy-link { text-decoration: underline; text-decoration-color: theme('colors.consoleLineLoud'); text-underline-offset: 4px; }
dt { margin-bottom: 6px; font-size: 13px; color: theme('colors.consoleTextDim'); }
button:focus-visible,a:focus-visible { outline: 2px solid theme('colors.consoleLink'); outline-offset: 3px; }
@media (max-width: 640px) { .policy-page { padding: 16px; } }
</style>
