<template>
  <section class="mt-6 space-y-3 text-gray-900 dark:text-gray-100" aria-labelledby="assets-heading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 id="assets-heading" class="text-lg font-semibold text-gray-900 dark:text-gray-100">Assets</h2>
        <p class="text-sm text-gray-500 dark:text-gray-400">
          Every asset admitted on this network. A pending one is decoded but inert until it is enabled here.
        </p>
      </div>
      <Button variant="secondary" :disabled="loading" :loader="loading" @click="() => void reload()">Refresh</Button>
    </div>
    <p v-if="error" class="text-sm text-red-700 dark:text-red-300">{{ error }}</p>
    <p v-if="enabled" class="rounded border border-green-300 p-3 text-sm text-green-800 dark:text-green-300">{{ enabled }}</p>

    <div class="overflow-x-auto">
      <table class="w-full text-left text-sm text-gray-900 dark:text-gray-100">
        <thead class="text-xs uppercase text-gray-500 dark:text-gray-400">
          <tr>
            <th class="py-2 pr-4">Asset</th>
            <th class="py-2 pr-4">Standard</th>
            <th class="py-2 pr-4">Identity</th>
            <th class="py-2 pr-4">Decimals</th>
            <th class="py-2 pr-4">State</th>
            <th class="py-2 pr-4">Capabilities</th>
            <th class="py-2 pr-4">Revision</th>
            <th class="py-2 pr-4">Verified at</th>
            <th class="py-2"></th>
          </tr>
        </thead>
        <tbody>
          <template v-for="asset in assets" :key="asset.id">
            <tr class="border-t border-gray-200 dark:border-gray-700">
              <td class="py-2 pr-4">
                <div class="flex min-w-0 items-center gap-3">
                  <img v-if="logoOf(asset)" :src="logoOf(asset)" :alt="`${asset.symbol} logo`" class="h-8 w-8 shrink-0 object-contain" />
                  <div
                    v-else
                    class="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-gray-100 text-sm font-semibold text-gray-700 ring-1 ring-gray-200 dark:bg-gray-800 dark:text-gray-200 dark:ring-gray-700"
                    aria-hidden="true"
                  >
                    {{ initialOf(asset) }}
                  </div>
                  <div class="min-w-0">
                    <div class="truncate font-medium text-gray-900 dark:text-gray-100">{{ asset.symbol }}</div>
                    <div class="truncate text-gray-500 dark:text-gray-400">{{ asset.name }}</div>
                  </div>
                </div>
              </td>
              <td class="py-2 pr-4">{{ asset.standard }}</td>
              <td class="py-2 pr-4"><code class="break-all">{{ identityOf(asset.onchain_identity) }}</code></td>
              <td class="py-2 pr-4 tabular-nums">{{ asset.decimals ?? "—" }}</td>
              <td class="py-2 pr-4">
                <span class="inline-flex whitespace-nowrap rounded-md border px-2 py-0.5 text-xs font-semibold" :class="stateClass[asset.state] ?? stateClass.other">
                  {{ asset.state }}
                </span>
                <span v-if="asset.reason_code" class="ml-1 text-gray-500 dark:text-gray-400">· {{ asset.reason_code }}</span>
              </td>
              <td class="py-2 pr-4 whitespace-nowrap">
                <span
                  v-for="capability in CAPABILITIES"
                  :key="capability"
                  :title="`${capability}: ${asset.capabilities?.[capability] ? 'enabled' : 'disabled'}`"
                  :aria-label="`${capability} ${asset.capabilities?.[capability] ? 'enabled' : 'disabled'}`"
                  class="mr-1 inline-block w-6 rounded px-1 text-center font-bold"
                  :class="asset.capabilities?.[capability] ? capabilityOn : capabilityOff"
                >{{ capability.charAt(0).toUpperCase() }}</span>
              </td>
              <td class="py-2 pr-4 tabular-nums">{{ asset.allowlist_revision }}</td>
              <td class="py-2 pr-4 tabular-nums">{{ asset.verified_position ?? "—" }}</td>
              <td class="py-2">
                <Button v-if="mayConfigure && canEnable(asset.state)" variant="secondary" :disabled="submitting" @click="openEnable(asset)">Enable</Button>
              </td>
            </tr>
            <tr v-if="enabling === asset.id" class="border-t border-gray-200 dark:border-gray-700">
              <td colspan="9" class="py-3">
                <div class="max-w-2xl space-y-3 rounded border border-gray-300 p-3 dark:border-gray-600">
                  <p class="font-medium">Enable {{ asset.symbol }} on this network</p>
                  <div class="flex flex-wrap gap-6">
                    <Checkbox v-model="form.deposit">Deposit</Checkbox>
                    <Checkbox v-model="form.withdraw">Withdraw</Checkbox>
                    <Checkbox v-model="form.sweep">Sweep</Checkbox>
                  </div>
                  <label class="block">
                    <span class="mb-1 block font-medium text-gray-900 dark:text-gray-300">Verified by</span>
                    <Input type="text" fullWidth v-model="form.verified_by" placeholder="How you verified the contract: explorer page, issuer's site, …" />
                  </label>
                  <label class="block">
                    <span class="mb-1 block font-medium text-gray-900 dark:text-gray-300">Reason</span>
                    <Input type="text" fullWidth v-model="form.reason" placeholder="Why this asset goes live now" />
                    <span class="mt-1 block text-gray-500 dark:text-gray-400">Both are recorded against your name in the console audit trail and on the backend's.</span>
                  </label>
                  <p v-if="enableError" role="alert" class="text-red-700 dark:text-red-300">{{ enableError }}</p>
                  <div class="flex gap-2">
                    <Button :disabled="submitting" :loader="submitting" @click="() => void submitEnable(asset)">Enable</Button>
                    <Button variant="secondary" :disabled="submitting" @click="enabling = null">Cancel</Button>
                  </div>
                </div>
              </td>
            </tr>
          </template>
          <tr v-if="!loading && assets.length === 0">
            <td colspan="9" class="py-2 text-gray-500 dark:text-gray-400">No assets are admitted on this network.</td>
          </tr>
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
  active: "border-green-300 bg-green-100 text-green-800 dark:border-green-700 dark:bg-green-900 dark:text-green-100",
  pending_validation: "border-yellow-300 bg-yellow-100 text-yellow-800 dark:border-yellow-700 dark:bg-yellow-900 dark:text-yellow-100",
  pending_backfill: "border-yellow-300 bg-yellow-100 text-yellow-800 dark:border-yellow-700 dark:bg-yellow-900 dark:text-yellow-100",
  quarantined: "border-red-300 bg-red-100 text-red-800 dark:border-red-700 dark:bg-red-900 dark:text-red-100",
  rejected: "border-red-300 bg-red-100 text-red-800 dark:border-red-700 dark:bg-red-900 dark:text-red-100",
  other: "border-gray-300 bg-gray-100 text-gray-800 dark:border-gray-600 dark:bg-gray-800 dark:text-gray-200",
};
const capabilityOn = "border border-green-300 text-green-700 dark:border-green-700 dark:text-green-300";
const capabilityOff = "border border-dotted border-gray-300 text-gray-400 dark:border-gray-700 dark:text-gray-500";

const loading = ref(false);
const error = ref("");
const assets = ref<NetworkAsset[]>([]);
const enabling = ref<string | null>(null);
const submitting = ref(false);
const enableError = ref("");
const enabled = ref("");
const form = ref({ deposit: true, withdraw: false, sweep: false, verified_by: "", reason: "" });

const logoOf = (asset: NetworkAsset) => chainLogoSrc(asset.logo_url);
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
