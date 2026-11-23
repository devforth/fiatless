<template>
  <section aria-labelledby="assets-heading" :aria-busy="loading">
    <LiveUpdates :topics="['sweeps']" @change="reload(true)" />
    <h3 id="assets-heading" class="m-0 px-3 pb-2 pt-4 text-sm font-semibold">Assets</h3>
    <p v-if="listingNote && assets.some((asset) => canEnable(asset.state))" class="s-muted m-0 px-3 pb-2">{{ listingNote }}</p>
    <p v-if="error" role="alert" class="s-bad m-0 px-3 pb-2">{{ error }}</p>
    <p v-if="notice" role="status" class="s-good m-0 px-3 pb-2">{{ notice }}</p>
    <p v-if="!loading && !error && !assets.length" class="s-muted m-0 px-3 pb-2">No assets</p>
    <ul v-if="assets.length" role="list" class="m-0 list-none p-0">
      <li v-for="asset in assets" :key="asset.id" class="border-t border-consoleLine px-3 py-2">
        <div class="flex min-h-[44px] flex-wrap items-center gap-x-6 gap-y-1">
          <span class="flex min-w-0 items-center gap-2">
            <img v-if="logoOf(asset)" :src="logoOf(asset)" alt="" class="h-5 w-5 shrink-0 object-contain" />
            <span class="font-semibold">{{ asset.symbol }}</span>
            <span class="s-muted">{{ asset.name }}</span>
            <StatusMark v-if="asset.state !== 'active'" tone="warn" :word="stateLabel(asset.state)" />
          </span>
          <span v-if="treasury?.[asset.id]"><span class="s-muted">On chain </span><span class="s-num font-semibold">{{ treasury[asset.id].onChain }}</span></span>
          <span v-if="treasury?.[asset.id]"><span class="s-muted">Ready </span><span class="s-num font-semibold">{{ treasury[asset.id].ready }}</span></span>
          <span class="s-muted">{{ capabilities(asset) }}</span>
          <span><span class="s-muted">Minimum </span><span class="s-num font-semibold">{{ policyText(asset) }}</span></span>
          <span class="ml-auto flex flex-wrap gap-2">
            <button v-if="maySweep && asset.state === 'active'" type="button" class="s-btn" :aria-expanded="editing === asset.id ? 'true' : 'false'" @click="openPolicy(asset)">Set<span class="sr-only"> {{ asset.symbol }} minimum</span></button>
            <button v-if="mayConfigure && canEnable(asset.state)" type="button" class="s-btn" :disabled="busy" @click="openEnable(asset)">Enable<span class="sr-only"> {{ asset.symbol }}</span></button>
          </span>
        </div>
        <p v-for="note in treasury?.[asset.id]?.notes ?? []" :key="note.text" class="m-0" :class="note.warn ? 's-warn' : 's-muted'">{{ note.text }}</p>

        <form v-if="editing === asset.id" class="mt-2 flex flex-wrap items-end gap-3" @submit.prevent="savePolicy(asset)">
          <label class="w-36"><span class="s-muted mb-1 block">Minimum, {{ asset.symbol }}</span><input v-model="policy.minimum" class="s-field" type="text" inputmode="decimal" autocomplete="off" /></label>
          <label class="w-28"><span class="s-muted mb-1 block">Keep</span><input v-model="policy.retain" class="s-field" type="text" inputmode="decimal" autocomplete="off" /></label>
          <label class="min-w-[14rem] flex-1"><span class="s-muted mb-1 block">Reason</span><input v-model="policy.reason" class="s-field" type="text" maxlength="200" autocomplete="off" /></label>
          <span class="flex flex-wrap gap-2">
            <button type="button" class="s-btn" :disabled="busy" @click="editing = null">Cancel</button>
            <button v-if="policyOf(asset)" type="button" class="s-btn" :disabled="busy || !policy.reason.trim()" @click="removePolicy(asset)">Remove</button>
            <button type="submit" class="s-btn s-btn-primary" :disabled="busy || !policy.reason.trim() || !policy.minimum.trim()">Save</button>
          </span>
        </form>

        <form v-if="enabling === asset.id" class="mt-2 flex flex-wrap items-end gap-3" @submit.prevent="submitEnable(asset)">
          <span class="flex min-h-[44px] items-center gap-4">
            <label class="flex items-center gap-2"><input v-model="enable.deposit" type="checkbox" class="h-4 w-4" />Deposits</label>
            <label class="flex items-center gap-2"><input v-model="enable.withdraw" type="checkbox" class="h-4 w-4" />Payouts</label>
          </span>
          <label class="min-w-[12rem] flex-1"><span class="s-muted mb-1 block">Verified by</span><input v-model="enable.verified_by" class="s-field" type="text" autocomplete="off" /></label>
          <label class="min-w-[12rem] flex-1"><span class="s-muted mb-1 block">Reason</span><input v-model="enable.reason" class="s-field" type="text" maxlength="200" autocomplete="off" /></label>
          <span class="flex flex-wrap gap-2">
            <button type="button" class="s-btn" :disabled="busy" @click="enabling = null">Cancel</button>
            <button type="submit" class="s-btn s-btn-primary" :disabled="busy">Enable {{ asset.symbol }}</button>
          </span>
        </form>
      </li>
    </ul>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import LiveUpdates from "./LiveUpdates.vue";
import StatusMark from "./StatusMark.vue";
import { can } from "./can";
import { chainLogoSrc } from "./chainLogo";
import { sweepPolicyText } from "./chainStatus";
import { buildEnableRequest, canEnable, describeErrorText, serverListingNote, type NetworkAsset } from "./addToken";
import { removeSweepPolicy, setSweepPolicy, SweepRefusedError, type SweepAsset } from "./sweeps";
import { runtimeModeMeta } from "./deploymentMode";

type TreasuryRow = { onChain: string; ready: string; notes: { text: string; warn: boolean }[] };

// `sweep` is the parent's read of /sweeps/assets, `treasury` its custody figures by asset; on "changed" it reads again.
const props = defineProps<{ networkId: string; adminUser?: unknown; sweep: { assets: SweepAsset[] } | null; treasury?: Record<string, TreasuryRow> }>();
const emit = defineEmits<{ (e: "changed"): void }>();
const core = useCoreStore();
// Mainnet has no enable route, so there a note replaces the Enable button.
const listingNote = computed(() => serverListingNote(runtimeModeMeta(core.config)));

// Routes and the backend enforce the same keys; these only decide rendering.
const mayConfigure = computed(() => !listingNote.value && can(props.adminUser, "custom:blockchains.configure"));
const maySweep = computed(() => can(props.adminUser, "custom:sweeps.run"));

const loading = ref(false);
const busy = ref(false);
const error = ref("");
const notice = ref("");
const assets = ref<NetworkAsset[]>([]);
const editing = ref<string | null>(null);
const enabling = ref<string | null>(null);
const policy = ref({ minimum: "", retain: "0", reason: "" });
const enable = ref({ deposit: true, withdraw: false, verified_by: "", reason: "" });

const logoOf = (asset: NetworkAsset) => can(props.adminUser, "custom:reference.read") ? chainLogoSrc(asset.logo_url) : "";
const stateLabel = (state: string) => state.charAt(0).toUpperCase() + state.slice(1).replaceAll("_", " ");
const capabilities = (asset: NetworkAsset) =>
  [asset.capabilities?.deposit ? "Deposits" : "", asset.capabilities?.withdraw ? "Payouts" : ""].filter(Boolean).join(" · ") || "Not enabled";
const policyOf = (asset: NetworkAsset) => props.sweep?.assets.find((row) => row.id === asset.id && row.minimum_sweep_amount !== null);
const policyText = (asset: NetworkAsset) => {
  const found = policyOf(asset);
  return found ? sweepPolicyText(found.minimum_sweep_amount, found.retain_amount) : "—";
};

// A signal reloads quietly and keeps the list if it fails: `error` may be holding the last action's refusal.
async function reload(quiet = false) {
  if (!quiet) loading.value = true;
  try {
    // One page of 100; follow next_cursor if a network ever holds more.
    const response = await fetch(`/admin/api/blockchains/${encodeURIComponent(props.networkId)}/assets?limit=100`, { cache: "no-store" });
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) throw new Error(describeErrorText(response.status, body));
    assets.value = ((body as { data?: NetworkAsset[] } | null)?.data ?? []).slice().sort((a, b) =>
      (a.standard === "native") !== (b.standard === "native") ? (a.standard === "native" ? -1 : 1) : a.symbol.localeCompare(b.symbol));
  } catch (cause) {
    if (!quiet) error.value = cause instanceof Error ? cause.message : "Could not read the network's assets.";
  } finally {
    if (!quiet) loading.value = false;
  }
}

function openPolicy(asset: NetworkAsset) {
  const found = policyOf(asset);
  editing.value = editing.value === asset.id ? null : asset.id;
  enabling.value = null;
  policy.value = { minimum: found?.minimum_sweep_amount ?? "", retain: found?.retain_amount ?? "0", reason: "" };
  error.value = notice.value = "";
}

function openEnable(asset: NetworkAsset) {
  enabling.value = asset.id;
  editing.value = null;
  enable.value = { deposit: true, withdraw: false, verified_by: "", reason: "" };
  error.value = notice.value = "";
}

/** Nothing is applied optimistically: the list shows what the backend last confirmed. */
async function change(action: () => Promise<unknown>, done: string) {
  if (busy.value) return;
  busy.value = true;
  error.value = notice.value = "";
  try {
    await action();
    editing.value = enabling.value = null;
    notice.value = done;
    emit("changed");
  } catch (cause) {
    error.value = cause instanceof SweepRefusedError ? `Refused: ${cause.message}` : cause instanceof Error ? cause.message : "The backend did not accept the change.";
  } finally {
    busy.value = false;
  }
}

// The lane reads a minimum at its next tick: nothing waits for a restart.
const savePolicy = (asset: NetworkAsset) =>
  change(() => setSweepPolicy(asset.id, policy.value.minimum.trim(), policy.value.retain.trim() || "0", policy.value.reason.trim()),
    `${asset.symbol} minimum saved`);

const removePolicy = (asset: NetworkAsset) =>
  change(() => removeSweepPolicy(asset.id, policy.value.reason.trim()), `${asset.symbol} sweeping stopped`);

const submitEnable = (asset: NetworkAsset) =>
  change(async () => {
    const built = buildEnableRequest(enable.value);
    if (!built.ok) throw new Error(built.error);
    const response = await fetch(`/admin/api/blockchains/${encodeURIComponent(props.networkId)}/assets/${encodeURIComponent(asset.id)}/enable`, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(built.body),
    });
    if (!response.ok) throw new Error(describeErrorText(response.status, await response.json().catch(() => null)));
    await reload();
  }, `${asset.symbol} enabled`);

onMounted(() => reload());
</script>
