<template>
  <section class="mt-6 space-y-4 rounded-md border border-consoleLineStrong bg-consoleSurface p-5 text-consoleText" aria-labelledby="assets-heading" :aria-busy="loading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 id="assets-heading" class="text-base font-semibold text-consoleText">Assets on this network</h2>
        <p class="mt-1 max-w-[76ch] text-sm leading-6 text-consoleTextDim">
          Native coins and tokens, their enabled operations, and the latest recorded verification.
        </p>
      </div>
      <Button variant="secondary" :disabled="loading" :loader="loading" @click="() => void reload()">Refresh</Button>
    </div>
    <p v-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <p v-if="enabled" role="status" class="rounded border border-pillPositiveEdge p-3 text-sm text-consolePositive">{{ enabled }}</p>
    <p v-if="loading && !assets.length" role="status" class="text-sm text-consoleTextDim">Reading network assets…</p>
    <p v-else-if="!assets.length && !error" class="text-sm text-consoleTextDim">No assets are registered on this network.</p>

    <div v-if="assets.length" class="overflow-x-auto">
      <table class="w-full text-left text-sm text-consoleText">
        <caption class="sr-only">Registered assets, capabilities and verification evidence for this network</caption>
        <thead class="text-[13px] text-consoleTextDim">
          <tr>
            <th scope="col" class="py-3 pr-4 font-medium">Asset</th>
            <th scope="col" class="py-3 pr-4 font-medium">Standard</th>
            <th scope="col" class="py-3 pr-4 font-medium">On-chain identity</th>
            <th scope="col" class="py-3 pr-4 text-right font-medium">Decimals</th>
            <th scope="col" class="py-3 pr-4 font-medium">State</th>
            <th scope="col" class="py-3 pr-4 font-medium">Capabilities</th>
            <th scope="col" class="py-3 pr-4 text-right font-medium">Revision</th>
            <th scope="col" class="py-3 pr-4 text-right font-medium">Verified position</th>
            <th scope="col" class="py-3"><span class="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          <template v-for="asset in assets" :key="asset.id">
            <tr class="border-t border-consoleLine align-top">
              <td class="py-2 pr-4">
                <div class="flex min-w-0 items-center gap-3">
                  <img v-if="logoOf(asset)" :src="logoOf(asset)" :alt="`${asset.symbol} logo`" class="h-8 w-8 shrink-0 object-contain" />
                  <div
                    v-else
                    class="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-consoleRaised text-sm font-semibold text-consoleTextDim ring-1 ring-consoleLine bg-consoleSurface text-consoleText"
                    aria-hidden="true"
                  >
                    {{ initialOf(asset) }}
                  </div>
                  <div class="min-w-0">
                    <div class="font-medium text-consoleText">{{ asset.symbol }}</div>
                    <div class="text-[13px] text-consoleTextDim">{{ asset.name }}</div>
                  </div>
                </div>
              </td>
              <td class="py-2 pr-4">{{ asset.standard }}</td>
              <td class="py-2 pr-4"><code class="inline-block min-w-[10ch] max-w-[32ch] break-all text-[13px] leading-6">{{ identityOf(asset.onchain_identity) }}</code></td>
              <td class="console-figure py-2 pr-4 text-right">{{ asset.decimals ?? "—" }}</td>
              <td class="py-2 pr-4">
                <span class="inline-flex whitespace-nowrap rounded-md border px-2 py-0.5 text-xs font-semibold" :class="stateClass[asset.state] ?? stateClass.other">
                  {{ asset.state.replaceAll('_', ' ') }}
                </span>
                <span v-if="asset.reason_code" class="ml-1 text-consoleTextDim">· {{ asset.reason_code }}</span>
              </td>
              <td class="py-2 pr-4">
                <div class="flex min-w-[150px] flex-wrap gap-1">
                <span
                  v-for="capability in CAPABILITIES"
                  :key="capability"
                  class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-xs"
                  :class="asset.capabilities?.[capability] ? capabilityOn : capabilityOff"
                >{{ capability.charAt(0).toUpperCase() + capability.slice(1) }} · {{ asset.capabilities?.[capability] ? 'on' : 'off' }}</span>
                </div>
              </td>
              <td class="console-figure py-2 pr-4 text-right">{{ asset.allowlist_revision }}</td>
              <td class="console-figure py-2 pr-4 text-right">{{ asset.verified_position ?? "—" }}</td>
              <td class="py-2">
                <Button v-if="mayConfigure && canEnable(asset.state)" variant="secondary" :disabled="submitting" @click="openEnable(asset)">Enable</Button>
              </td>
            </tr>
            <tr v-if="enabling === asset.id" class="border-t border-consoleLine">
              <td colspan="9" class="py-3">
                <div class="max-w-2xl space-y-3 rounded border border-consoleLine p-3 border-consoleLineStrong">
                  <p class="font-medium">Enable {{ asset.symbol }} on this network</p>
                  <div class="flex flex-wrap gap-6">
                    <Checkbox v-model="form.deposit">Deposit</Checkbox>
                    <Checkbox v-model="form.withdraw">Withdraw</Checkbox>
                    <Checkbox v-model="form.sweep">Sweep</Checkbox>
                  </div>
                  <label class="block">
                    <span class="mb-1 block font-medium text-consoleText text-consoleTextDim">Verified by</span>
                    <Input type="text" fullWidth v-model="form.verified_by" placeholder="How you verified the contract: explorer page, issuer's site, …" />
                  </label>
                  <label class="block">
                    <span class="mb-1 block font-medium text-consoleText text-consoleTextDim">Reason</span>
                    <Input type="text" fullWidth v-model="form.reason" placeholder="Why this asset goes live now" />
                    <span class="mt-1 block text-consoleTextDim">Both are recorded against your name in the console audit trail and on the backend's.</span>
                  </label>
                  <p v-if="enableError" role="alert" class="text-consoleNegative">{{ enableError }}</p>
                  <div class="flex gap-2">
                    <Button :disabled="submitting" :loader="submitting" @click="() => void submitEnable(asset)">Enable</Button>
                    <Button variant="secondary" :disabled="submitting" @click="enabling = null">Cancel</Button>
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
import { Button, Checkbox, Input } from "@/afcl";
import { can } from "./can";
import { chainLogoSrc } from "./chainLogo";
import { buildEnableRequest, canEnable, describeErrorText, identityOf, type NetworkAsset } from "./addToken";

const props = defineProps<{
  record: Record<string, any>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: unknown;
}>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayConfigure = computed(() => can(props.adminUser, "custom:blockchains.configure"));

const CAPABILITIES = ["deposit", "withdraw", "sweep"] as const;

const stateClass: Record<string, string> = {
  active: "border-pillPositiveEdge bg-pillPositiveFill text-consolePositive border-pillPositiveEdge bg-pillPositiveFill text-consolePositive",
  pending_validation: "border-pillWarningEdge bg-pillWarningFill text-consoleWarning border-pillWarningEdge bg-pillWarningFill text-consoleWarning",
  pending_backfill: "border-pillWarningEdge bg-pillWarningFill text-consoleWarning border-pillWarningEdge bg-pillWarningFill text-consoleWarning",
  quarantined: "border-pillNegativeEdge bg-pillNegativeFill text-consoleNegative border-pillNegativeEdge bg-pillNegativeFill text-consoleNegative",
  rejected: "border-pillNegativeEdge bg-pillNegativeFill text-consoleNegative border-pillNegativeEdge bg-pillNegativeFill text-consoleNegative",
  other: "border-consoleLine bg-consoleRaised text-consoleText border-consoleLineStrong bg-consoleSurface text-consoleText",
};
const capabilityOn = "border border-pillPositiveEdge text-consolePositive border-pillPositiveEdge text-consolePositive";
const capabilityOff = "border border-dotted border-consoleLineStrong text-consoleTextDim border-consoleLineStrong text-consoleTextDim";

const loading = ref(false);
const error = ref("");
const assets = ref<NetworkAsset[]>([]);
const enabling = ref<string | null>(null);
const submitting = ref(false);
const enableError = ref("");
const enabled = ref("");
const form = ref({ deposit: true, withdraw: false, sweep: false, verified_by: "", reason: "" });

const logoOf = (asset: NetworkAsset) => can(props.adminUser, "custom:reference.read") ? chainLogoSrc(asset.logo_url) : "";
const initialOf = (asset: NetworkAsset) => String(asset.symbol || asset.name || "?").charAt(0).toUpperCase();

function networkId(): string | null {
  const id = props.record?.id;
  return id ? String(id) : null;
}

async function reload() {
  const id = networkId();
  if (!id || loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    // ponytail: one page of 100 assets; page with next_cursor if a network ever holds more.
    const response = await fetch(`/admin/api/blockchains/${encodeURIComponent(id)}/assets?limit=100`, { cache: "no-store" });
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) throw new Error(describeErrorText(response.status, body));
    assets.value = ((body as { data?: NetworkAsset[] } | null)?.data ?? []).slice().sort((a, b) => {
      if ((a.standard === "native") !== (b.standard === "native")) return a.standard === "native" ? -1 : 1;
      return a.symbol.localeCompare(b.symbol);
    });
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not read the network's assets.";
  } finally {
    loading.value = false;
  }
}

function openEnable(asset: NetworkAsset) {
  enabling.value = asset.id;
  enableError.value = "";
  enabled.value = "";
  form.value = { deposit: true, withdraw: false, sweep: false, verified_by: "", reason: "" };
}

async function submitEnable(asset: NetworkAsset) {
  if (submitting.value) return;
  const id = networkId();
  if (!id) return;
  const built = buildEnableRequest(form.value);
  if (!built.ok) {
    enableError.value = built.error;
    return;
  }
  submitting.value = true;
  enableError.value = "";
  try {
    const response = await fetch(
      `/admin/api/blockchains/${encodeURIComponent(id)}/assets/${encodeURIComponent(asset.id)}/enable`,
      { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(built.body) },
    );
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) {
      enableError.value = describeErrorText(response.status, body);
      return;
    }
    const answer = (body ?? {}) as { verified_position?: unknown; verified_block_hash?: unknown };
    enabled.value = `${asset.symbol} enabled, verified at position ${String(answer.verified_position ?? "?")} (${String(answer.verified_block_hash ?? "?")}).`;
    enabling.value = null;
    await reload();
  } catch (cause) {
    enableError.value = cause instanceof Error ? cause.message : "Could not reach the console.";
  } finally {
    submitting.value = false;
  }
}

onMounted(() => {
  if (!networkId()) {
    error.value = "This record has no network id.";
    return;
  }
  void reload();
});
</script>
