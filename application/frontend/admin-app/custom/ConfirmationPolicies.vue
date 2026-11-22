<template>
  <main class="p-6 text-consoleText" :aria-busy="loading">
    <PageHeader title="Confirmations" :subtitle="network ? networkLabel(network) : undefined">
      <template #actions><a :href="`${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(networkId)}`" class="text-consoleLink hover:underline">← Network</a></template>
    </PageHeader>
    <p v-for="message in errors" :key="message" role="alert" class="mb-3 text-sm text-consoleNegative">{{ message }}</p>
    <p v-if="notice" role="status" class="mb-3 text-sm text-consolePositive">{{ notice }}</p>
    <template v-if="!loading">
      <div v-if="policy" class="mb-4 flex flex-wrap items-baseline gap-3">
        <span class="font-mono text-[30px] font-semibold leading-none">{{ policy.required_confirmation_count ?? policy.target_phase }}</span>
        <span class="text-sm text-consoleTextDim">{{ policy.mode === 'count' ? 'confirmations required' : 'phase required' }}</span>
        <Dialog v-if="mayConfigure" header="Change confirmations" class="w-[calc(100vw-2rem)] max-w-[520px]" :buttons="dialogButtons" :close-by-click-outside="false">
          <template #trigger><Button variant="secondary" @click="openDialog">Change</Button></template>
          <div class="space-y-4 text-sm text-consoleText">
            <label class="block">Required confirmations<Input v-model="nextCount" class="mt-1 w-full" type="number" :min="1" :max="1000" /></label>
            <label class="block">Reason<Input v-model="reason" class="mt-1 w-full" placeholder="Recorded against this version, permanently" /></label>
            <p v-if="lowering" role="alert" class="rounded border border-pillWarningEdge bg-pillWarningFill p-3 text-consoleWarning">Lowering the bar credits deposits on less finality. A reorg can still take back money released under the lower rule.</p>
            <p v-if="submitError" role="alert" class="text-consoleNegative">{{ submitError }}</p>
          </div>
        </Dialog>
        <p v-else-if="onMainnet" class="basis-full text-sm text-consoleTextDim">On mainnet, a confirmation policy changes only by a reviewed rotation on the server, as section 3 of the mainnet launch checklist says.</p>
      </div>
      <p v-else-if="network" class="mb-4 text-sm text-consoleTextDim">No rule: deposits on this network cannot be credited.</p>
      <p v-else-if="!errors.length" class="mb-4 text-sm text-consoleTextDim">No rule is available for this network.</p>
      <Evidence v-if="head" title="History">
        <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1">
          <dt class="text-consoleTextDim">Version</dt><dd>{{ head.policy_version }}</dd>
          <dt class="text-consoleTextDim">Activated by</dt><dd class="break-words">{{ head.activated_by || '—' }}</dd>
          <dt class="text-consoleTextDim">Activated at</dt><dd>{{ formatConsoleDateTime(head.activated_at) || '—' }}</dd>
          <dt class="text-consoleTextDim">Reason</dt><dd class="whitespace-pre-wrap break-words">{{ head.activation_reason || '—' }}</dd>
          <dt class="text-consoleTextDim">Policy ID</dt><dd class="break-all font-mono">{{ head.policy_id }}</dd>
        </dl>
      </Evidence>
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import { Button, Dialog, Input } from "@/afcl";
import PageHeader from "./PageHeader.vue";
import { setPageTitle } from "./pageTitle";
import Evidence from "./Evidence.vue";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatConsoleDateTime } from "./consoleDate";
import { runtimeCatalog } from "./catalogData";
import { type CatalogNetwork, networkLabel } from "./coinDeployments";
import { resolveDeploymentMode, runtimeModeMeta } from "./deploymentMode";

onMounted(() => setPageTitle("Confirmation policy"));

// The list moved into Networks; this page is the "Change" target for one network.
type Policy = { version: number; mode: string; required_confirmation_count: number | null; target_phase: string | null };
type Head = { policy_id: string; policy_version: number; activated_by: string; activated_at: string; activation_reason: string };

const core = useCoreStore();
const route = useRoute();
const router = useRouter();
const user = computed(() => core.adminUser);
const networkId = computed(() => String(route.params.networkId || route.query.network || ""));

const network = ref<CatalogNetwork | null>(null);
const policy = ref<Policy | null>(null);
const head = ref<Head | null>(null);
const loading = ref(true);
const errors = ref<string[]>([]);
const notice = ref("");
const nextCount = ref<number | string>("");
const reason = ref("");
const submitting = ref(false);
const submitError = ref("");

// Mainnet mounts no policy route.
const onMainnet = computed(() => resolveDeploymentMode(runtimeModeMeta(core.config)) === "mainnet");
const mayConfigure = computed(() => !onMainnet.value && policy.value?.mode === "count" && can(user.value, "custom:confirmation_policy.configure"));
const lowering = computed(() => Number(nextCount.value) > 0 && Number(nextCount.value) < (policy.value?.required_confirmation_count ?? 0));
const canSubmit = computed(() => mayConfigure.value && !submitting.value && reason.value.trim() !== ""
  && Number.isInteger(Number(nextCount.value)) && Number(nextCount.value) >= 1 && Number(nextCount.value) <= 1000
  && Number(nextCount.value) !== policy.value?.required_confirmation_count);
const dialogButtons = computed(() => [
  { label: "Cancel", options: { variant: "secondary", disabled: submitting.value }, onclick: (dialog: { hide: () => void }) => dialog.hide() },
  { label: `Activate version ${(policy.value?.version || 0) + 1}`, options: { disabled: !canSubmit.value, loader: submitting.value }, onclick: (dialog: { hide: () => void }) => submit(dialog) },
]);

function openDialog() {
  nextCount.value = policy.value?.required_confirmation_count ?? "";
  reason.value = "";
  submitError.value = "";
}

async function submit(dialog: { hide: () => void }) {
  if (!canSubmit.value) return;
  submitting.value = true;
  submitError.value = "";
  try {
    const response = await fetch(`/admin/api/blockchains/${encodeURIComponent(networkId.value)}/confirmation-policy`, {
      method: "POST", headers: { "Content-Type": "application/json" }, signal: AbortSignal.timeout(15000),
      body: JSON.stringify({ required_confirmation_count: Number(nextCount.value), change_reason: reason.value.trim() }),
    });
    const body = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(body.error || `The change was refused (${response.status}).`);
    dialog.hide();
    notice.value = `Version ${body.version} activated.`;
    await load();
  } catch (cause) {
    submitError.value = cause instanceof Error ? cause.message : "The change could not be submitted.";
  } finally {
    submitting.value = false;
  }
}

async function load() {
  loading.value = true;
  errors.value = [];
  const jobs = [
    can(user.value, "custom:reference.read") && runtimeCatalog<CatalogNetwork & { confirmation_policy: Policy | null }>(user.value, "networks").then((rows) => {
      const found = rows.find((row) => row.id === networkId.value);
      network.value = found ?? null;
      policy.value = found?.confirmation_policy ?? null;
    }),
    can(user.value, "confirmation_policy_heads:show") && callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
      source: "show", resourceId: "confirmation_policy_heads", limit: 1, offset: 0, sort: [],
      filters: [{ field: "blockchain_id", operator: "eq", value: networkId.value }],
    } }).then((answer) => {
      if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error || "The active policy could not be read.");
      head.value = answer.data[0] ?? null;
    }),
  ];
  for (const result of await Promise.allSettled(jobs)) {
    if (result.status === "rejected") errors.value.push(result.reason instanceof Error ? result.reason.message : "The policy could not be read.");
  }
  loading.value = false;
}

onMounted(() => {
  if (!networkId.value) {
    void router.replace("/resource/blockchains");
    return;
  }
  void load();
});
</script>
