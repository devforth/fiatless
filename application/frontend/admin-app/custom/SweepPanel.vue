<template>
  <!-- The show page's injected area inherits a dim default in dark mode; the
       panel names its own text colour so headings, cells and symbols read. -->
  <section class="mt-6 space-y-4 text-gray-900 dark:text-gray-100" aria-labelledby="sweeping-heading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 id="sweeping-heading" class="text-lg font-semibold">Sweeping</h2>
        <p class="text-sm text-gray-500 dark:text-gray-400">
          <template v-if="laneEnabled === null">Reading the lane…</template>
          <template v-else-if="laneEnabled">
            A consolidation lane for this network is running in the backend; it opens a session
            every poll interval for each enabled asset with something to sweep.
          </template>
          <template v-else>
            No consolidation lane for this network is enabled in the backend, so nothing is swept and
            "Sweep now" is refused. Enabling one is a backend configuration change and a restart.
          </template>
        </p>
      </div>
      <div class="flex gap-2">
        <!-- SweepNow gates its own trigger on custom:sweeps.run, so the session has to reach it. -->
        <SweepNow :record="record" :adminUser="adminUser" @opened="() => void loadSessions()" />
        <Button variant="secondary" :disabled="loading" :loader="loading" @click="() => void reload()">Refresh</Button>
      </div>
    </div>
    <p v-if="error" class="text-sm text-red-700 dark:text-red-300">{{ error }}</p>

    <div class="space-y-2">
      <h3 class="font-medium">Assets</h3>
      <p class="text-sm text-gray-500 dark:text-gray-400">
        The gate is <code>chain_asset_states.sweep_enabled</code>, read by every sweep tick; a change
        takes effect on the next one, with no restart. Only an active asset can carry it.
      </p>
      <label v-if="maySweep" class="block max-w-xl text-sm">
        <span class="mb-1 block font-medium">Reason for the next change</span>
        <Input type="text" fullWidth v-model="reason" placeholder="Pausing USDT consolidation during the fee spike" />
        <span class="mt-1 block text-gray-500 dark:text-gray-400">
          Required before a gate can be flipped; recorded against your name in the console audit trail and on the backend's.
        </span>
      </label>
      <p v-if="gateError" class="text-sm text-red-700 dark:text-red-300">{{ gateError }}</p>
      <div class="overflow-x-auto">
        <table class="w-full text-left text-sm">
          <thead class="text-xs uppercase text-gray-500 dark:text-gray-400">
            <tr>
              <th class="py-2 pr-4">Asset</th>
              <th class="py-2 pr-4">Standard</th>
              <th class="py-2 pr-4">State</th>
              <th class="py-2 pr-4">Sweep</th>
              <th class="py-2 pr-4">Changed</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="asset in assets" :key="asset.id" class="border-t border-gray-200 dark:border-gray-700">
              <td class="py-2 pr-4">{{ asset.symbol }} <span class="text-gray-500 dark:text-gray-400">{{ asset.name }}</span></td>
              <td class="py-2 pr-4">{{ asset.standard }}</td>
              <td class="py-2 pr-4">{{ asset.state }}</td>
              <td class="py-2 pr-4">
                <Toggle
                  v-if="maySweep"
                  :modelValue="asset.sweep_enabled"
                  :disabled="asset.state !== 'active' || flipping !== null || reason.trim() === ''"
                  @update:modelValue="(enabled: boolean) => void flip(asset, enabled)"
                ><span class="text-gray-700 dark:text-gray-300">{{ asset.sweep_enabled ? "enabled" : "disabled" }}</span></Toggle>
                <span v-else class="text-gray-700 dark:text-gray-300">{{ asset.sweep_enabled ? "enabled" : "disabled" }}</span>
              </td>
              <td class="py-2 pr-4">{{ date(asset.updated_at) }}</td>
            </tr>
            <tr v-if="!loading && assets.length === 0">
              <td colspan="5" class="py-2 text-gray-500 dark:text-gray-400">No assets are admitted on this network.</td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>

    <div class="space-y-2">
      <h3 class="font-medium">Recent sessions</h3>
      <div class="overflow-x-auto">
        <table class="w-full text-left text-sm">
          <thead class="text-xs uppercase text-gray-500 dark:text-gray-400">
            <tr>
              <th class="py-2 pr-4">Session</th>
              <th class="py-2 pr-4">Asset</th>
              <th class="py-2 pr-4">State</th>
              <th class="py-2 pr-4">Opened</th>
              <th class="py-2 pr-4">Completed</th>
              <th class="py-2 pr-4">Items</th>
              <th class="py-2 pr-4">Opened by</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="session in sessions" :key="session.id" class="border-t border-gray-200 dark:border-gray-700">
              <td class="py-2 pr-4 tabular-nums"><code :title="session.id">{{ shortId(session.id) }}</code></td>
              <td class="py-2 pr-4">{{ session.asset_key }}</td>
              <td class="py-2 pr-4">
                {{ session.state }}<span v-if="session.failure_code" class="text-red-700 dark:text-red-300"> · {{ session.failure_code }}</span>
              </td>
              <td class="py-2 pr-4">{{ date(session.opened_at) }}</td>
              <td class="py-2 pr-4">{{ session.completed_at ? date(session.completed_at) : "—" }}</td>
              <td class="py-2 pr-4 tabular-nums" :title="items(session)">
                {{ session.items_total }} <span class="text-gray-500 dark:text-gray-400">({{ items(session) }})</span>
              </td>
              <td class="py-2 pr-4">{{ session.created_by }}</td>
            </tr>
            <tr v-if="!loading && sessions.length === 0">
              <td colspan="7" class="py-2 text-gray-500 dark:text-gray-400">No sessions yet.</td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { Button, Input, Toggle } from "@/afcl";
import SweepNow from "./SweepNow.vue";
import { can } from "./can";
import { formatConsoleDateTime } from "./consoleDate";
import {
  loadSweepAssets,
  loadSweepSessions,
  setSweepGate,
  shortId,
  SweepRefusedError,
  type SweepAsset,
  type SweepSession,
} from "./sweeps";

const props = defineProps<{
  record: Record<string, any>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: unknown;
}>();

// The console route and the backend enforce the same key; this only decides rendering.
const maySweep = computed(() => can(props.adminUser, "custom:sweeps.run"));

const loading = ref(false);
const error = ref("");
const laneEnabled = ref<boolean | null>(null);
const assets = ref<SweepAsset[]>([]);
const sessions = ref<SweepSession[]>([]);
const reason = ref("");
const flipping = ref<string | null>(null);
const gateError = ref("");

const date = (value: unknown) => formatConsoleDateTime(value);
const items = (session: SweepSession) =>
  `${session.items_queued} queued, ${session.items_reserved} reserved, ${session.items_settled} settled, ${session.items_skipped} skipped`;

function networkId(): string | null {
  const id = props.record?.id;
  return id ? String(id) : null;
}

async function loadAssets() {
  const id = networkId();
  if (!id) return;
  const answer = await loadSweepAssets(id);
  laneEnabled.value = answer.lane_enabled;
  assets.value = answer.assets;
}

async function loadSessions() {
  const id = networkId();
  if (!id) return;
  sessions.value = (await loadSweepSessions(id)).sessions;
}

async function reload() {
  if (loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    await Promise.all([loadAssets(), loadSessions()]);
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not read the sweep state.";
  } finally {
    loading.value = false;
  }
}

/**
 * Nothing is applied optimistically: the toggle keeps the state the backend
 * last confirmed until it confirms another, so a refusal reads as a refusal.
 */
async function flip(asset: SweepAsset, enabled: boolean) {
  if (flipping.value !== null) return;
  const why = reason.value.trim();
  if (why === "") return;
  flipping.value = asset.id;
  gateError.value = "";
  try {
    await setSweepGate(asset.id, enabled, why);
    await loadAssets();
  } catch (cause) {
    gateError.value =
      cause instanceof SweepRefusedError
        ? `Refused: ${cause.reason} — ${cause.message}`
        : cause instanceof Error
          ? cause.message
          : "Could not change the gate.";
    // Re-read so the toggle shows what the database holds, not the attempt.
    await loadAssets().catch(() => undefined);
  } finally {
    flipping.value = null;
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
