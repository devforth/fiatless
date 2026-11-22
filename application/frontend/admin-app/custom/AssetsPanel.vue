<template>
  <section class="space-y-2" aria-labelledby="assets-heading" :aria-busy="loading">
    <LiveUpdates :topics="['sweeps']" @change="reload(true)" />
    <h2 id="assets-heading" class="text-base font-semibold">Assets</h2>
    <p v-if="sweepPolicyNote" class="text-sm text-consoleTextDim">{{ sweepPolicyNote }}</p>
    <p v-if="listingNote && assets.some((asset) => canEnable(asset.state))" class="text-sm text-consoleTextDim">{{ listingNote }}</p>
    <p v-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <p v-if="notice" role="status" class="text-sm text-consolePositive">{{ notice }}</p>
    <p v-if="!loading && !error && !assets.length" class="text-sm text-consoleTextDim">No assets on this network.</p>
    <div v-if="assets.length" class="overflow-x-auto">
      <table class="w-full text-left text-sm">
        <thead class="text-xs uppercase text-consoleTextDim">
          <tr>
            <th scope="col" class="py-2 pr-4">Asset</th>
            <th scope="col" class="py-2 pr-4">Deposits</th>
            <th scope="col" class="py-2 pr-4">Withdrawals</th>
            <th v-if="!sweepPolicyNote" scope="col" class="py-2 pr-4">Sweep policy<InfoTip text="Sweeps a deposit wallet to the treasury once it holds the minimum, leaving the kept amount. A token needs the native asset's policy first." /></th>
            <th scope="col" class="py-2"><span class="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          <template v-for="asset in assets" :key="asset.id">
            <tr class="border-t border-consoleLine">
              <td class="py-2 pr-4">
                <div class="flex items-center gap-2">
                  <img v-if="logoOf(asset)" :src="logoOf(asset)" alt="" class="h-6 w-6 shrink-0 object-contain" />
                  <span class="font-medium">{{ asset.symbol }}</span>
                  <span class="text-consoleTextDim">{{ asset.name }}</span>
                  <span v-if="asset.state !== 'active'" class="rounded border border-pillWarningEdge bg-pillWarningFill px-1.5 text-xs text-pillWarningText" :title="asset.reason_code ?? undefined">{{ stateLabel(asset.state) }}</span>
                </div>
              </td>
              <td class="py-2 pr-4"><span role="img" :aria-label="asset.capabilities?.deposit ? 'On' : 'Off'" :class="asset.capabilities?.deposit ? 'text-consolePositive' : 'text-consoleTextFaint'">{{ asset.capabilities?.deposit ? '✓' : '–' }}</span></td>
              <td class="py-2 pr-4"><span role="img" :aria-label="asset.capabilities?.withdraw ? 'On' : 'Off'" :class="asset.capabilities?.withdraw ? 'text-consolePositive' : 'text-consoleTextFaint'">{{ asset.capabilities?.withdraw ? '✓' : '–' }}</span></td>
              <td v-if="!sweepPolicyNote" class="py-2 pr-4 tabular-nums">
                <button v-if="maySweep && asset.state === 'active'" type="button" class="text-consoleLink underline decoration-dotted underline-offset-4" @click="openPolicy(asset)">{{ policyOf(asset) ? policyText(asset) : 'Set' }}</button>
                <span v-else class="text-consoleTextDim">{{ policyText(asset) }}</span>
              </td>
              <td class="py-2 text-right">
                <Button v-if="mayConfigure && canEnable(asset.state)" variant="secondary" :disabled="busy" @click="openEnable(asset)">Enable</Button>
              </td>
            </tr>
            <tr v-if="editing === asset.id" class="border-t border-consoleLine">
              <td colspan="5" class="py-3">
                <div class="flex max-w-3xl flex-wrap items-end gap-3">
                  <label class="text-sm"><span class="mb-1 block">Minimum, {{ asset.symbol }}</span><Input type="text" v-model="policy.minimum" placeholder="10" /></label>
                  <label class="text-sm"><span class="mb-1 block">Keep</span><Input type="text" v-model="policy.retain" placeholder="0" /></label>
                  <label class="min-w-[16rem] flex-1 text-sm"><span class="mb-1 block">Reason</span><Input type="text" fullWidth v-model="policy.reason" placeholder="Consolidate USDT above 10" /></label>
                  <Button :disabled="busy || !policy.reason.trim() || !policy.minimum.trim()" :loader="busy" @click="() => void savePolicy(asset)">Save policy</Button>
                  <Button v-if="policyOf(asset)" variant="secondary" :disabled="busy || !policy.reason.trim()" @click="() => void removePolicy(asset)">Remove policy</Button>
                  <Button variant="secondary" :disabled="busy" @click="editing = null">Cancel</Button>
                </div>
              </td>
            </tr>
            <tr v-if="enabling === asset.id" class="border-t border-consoleLine">
              <td colspan="5" class="py-3">
                <div class="max-w-2xl space-y-3">
                  <div class="flex gap-6"><Checkbox v-model="enable.deposit">Deposit</Checkbox><Checkbox v-model="enable.withdraw">Withdraw</Checkbox></div>
                  <label class="block text-sm"><span class="mb-1 block">Verified by</span><Input type="text" fullWidth v-model="enable.verified_by" placeholder="Explorer page, issuer's site, …" /></label>
                  <label class="block text-sm"><span class="mb-1 block">Reason</span><Input type="text" fullWidth v-model="enable.reason" placeholder="Why this asset goes live now" /></label>
                  <div class="flex gap-2">
                    <Button :disabled="busy" :loader="busy" @click="() => void submitEnable(asset)">Enable {{ asset.symbol }}</Button>
                    <Button variant="secondary" :disabled="busy" @click="enabling = null">Cancel</Button>
                  </div>
                </div>
              </td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import { Button, Checkbox, Input } from "@/afcl";
import InfoTip from "./InfoTip.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { can } from "./can";
import { chainLogoSrc } from "./chainLogo";
import { sweepPolicyText } from "./chainStatus";
import { buildEnableRequest, canEnable, describeErrorText, serverListingNote, type NetworkAsset } from "./addToken";
import { removeSweepPolicy, setSweepPolicy, SweepRefusedError, type SweepAsset } from "./sweeps";
import { runtimeModeMeta } from "./deploymentMode";

// `sweep` is the parent's read of /sweeps/assets; this panel asks it to re-read after a change.
// Mainnet mounts no sweep route, so there the note replaces the policy column.
const props = defineProps<{ networkId: string; adminUser?: unknown; sweep: { assets: SweepAsset[] } | null; sweepPolicyNote?: string }>();
const emit = defineEmits<{ (e: "changed"): void }>();
const core = useCoreStore();
// Nor an enable route, so there a note replaces the Enable button.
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
const policyOf = (asset: NetworkAsset) => props.sweep?.assets.find((row) => row.id === asset.id && row.minimum_sweep_amount !== null);
const policyText = (asset: NetworkAsset) => {
  const found = policyOf(asset);
  return found ? sweepPolicyText(found.minimum_sweep_amount, found.retain_amount) : "—";
};

// A signal reloads quietly and keeps the table if it fails: `error` may be holding the last action's refusal.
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
  editing.value = asset.id;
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

/** Nothing is applied optimistically: the table shows what the backend last confirmed. */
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

const savePolicy = (asset: NetworkAsset) =>
  change(() => setSweepPolicy(asset.id, policy.value.minimum.trim(), policy.value.retain.trim() || "0", policy.value.reason.trim()),
    `${asset.symbol}: policy saved. Applies at the next backend restart.`);

const removePolicy = (asset: NetworkAsset) =>
  change(() => removeSweepPolicy(asset.id, policy.value.reason.trim()), `${asset.symbol}: policy removed. Sweeping stops at the next tick.`);

const submitEnable = (asset: NetworkAsset) =>
  change(async () => {
    const built = buildEnableRequest(enable.value);
    if (!built.ok) throw new Error(built.error);
    const response = await fetch(`/admin/api/blockchains/${encodeURIComponent(props.networkId)}/assets/${encodeURIComponent(asset.id)}/enable`, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(built.body),
    });
    if (!response.ok) throw new Error(describeErrorText(response.status, await response.json().catch(() => null)));
    await reload();
  }, `${asset.symbol} enabled.`);

onMounted(() => reload());
</script>
