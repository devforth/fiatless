<template>
  <!-- The show page's injected area inherits a dim default in dark mode; the
       panel names its own text colour so headings, cells and symbols read. -->
  <section class="mt-6 space-y-4 text-consoleText" aria-labelledby="sweeping-heading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 id="sweeping-heading" class="text-lg font-semibold">Sweeping</h2>
        <p class="text-sm text-consoleTextDim">
          <template v-if="laneEnabled === null">Reading the lane…</template>
          <template v-else-if="laneEnabled">
            A consolidation lane for this network is running in the backend; it opens a session
            every poll interval for each asset with a sweep policy and something to sweep.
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
    <p v-if="error" class="text-sm text-consoleNegative">{{ error }}</p>

    <div class="space-y-2">
      <h3 class="font-medium">Assets</h3>
      <p class="text-sm text-consoleTextDim">
        A sweep policy moves a deposit wallet's balance to the treasury once it reaches the minimum, leaving the
        kept amount behind. A token needs the native asset's policy first, because the native asset pays its fee.
        A new or changed policy takes effect when the backend restarts; removing one stops sweeping at the next tick.
      </p>
      <label v-if="maySweep" class="block max-w-xl text-sm">
        <span class="mb-1 block font-medium">Reason for the next change</span>
        <Input type="text" fullWidth v-model="reason" placeholder="Consolidate USDT above 10" />
        <span class="mt-1 block text-consoleTextDim">
          Required before a policy can be set or removed; recorded against your name in the console audit trail and on the backend's.
        </span>
      </label>
      <p v-if="policyError" class="text-sm text-consoleNegative">{{ policyError }}</p>
      <p v-if="policyNotice" class="text-sm">{{ policyNotice }}</p>
      <div class="overflow-x-auto">
        <table class="w-full text-left text-sm">
          <thead class="text-xs uppercase text-consoleTextDim">
            <tr>
              <th class="py-2 pr-4">Asset</th>
              <th class="py-2 pr-4">Standard</th>
              <th class="py-2 pr-4">State</th>
              <th class="py-2 pr-4">Sweep policy</th>
              <th class="py-2 pr-4">Changed</th>
              <th v-if="maySweep" class="py-2"></th>
            </tr>
          </thead>
          <tbody>
            <template v-for="asset in assets" :key="asset.id">
              <tr class="border-t border-consoleLine">
                <td class="py-2 pr-4">{{ asset.symbol }} <span class="text-consoleTextDim">{{ asset.name }}</span></td>
                <td class="py-2 pr-4">{{ asset.standard }}</td>
                <td class="py-2 pr-4">{{ asset.state }}</td>
                <td class="py-2 pr-4 tabular-nums">
                  <template v-if="asset.minimum_sweep_amount !== null">
                    from {{ asset.minimum_sweep_amount }}<span class="text-consoleTextDim">, keeps {{ asset.retain_amount }}</span>
                  </template>
                  <span v-else class="text-consoleTextDim">{{ asset.sweep_enabled ? "on, set by the backend" : "none" }}</span>
                </td>
                <td class="py-2 pr-4">{{ date(asset.updated_at) }}</td>
                <td v-if="maySweep" class="py-2">
                  <div class="flex justify-end gap-2">
                    <Button variant="secondary" :disabled="asset.state !== 'active' || busy" @click="openEditor(asset)">
                      {{ asset.minimum_sweep_amount === null ? "Set policy" : "Edit" }}
                    </Button>
                    <Button
                      v-if="asset.minimum_sweep_amount !== null"
                      variant="secondary"
                      :disabled="busy || reason.trim() === ''"
                      @click="() => void remove(asset)"
                    >Remove</Button>
                  </div>
                </td>
              </tr>
              <tr v-if="editing === asset.id" class="border-t border-consoleLine">
                <td colspan="6" class="py-3">
                  <div class="flex max-w-2xl flex-wrap items-end gap-3">
                    <label class="text-sm">
                      <span class="mb-1 block font-medium">Minimum, {{ asset.symbol }}</span>
                      <Input type="text" v-model="draft.minimum" placeholder="10" />
                    </label>
                    <label class="text-sm">
                      <span class="mb-1 block font-medium">Keep in the wallet</span>
                      <Input type="text" v-model="draft.retain" placeholder="0" />
                    </label>
                    <Button
                      :disabled="busy || reason.trim() === '' || draft.minimum.trim() === ''"
                      :loader="busy"
                      @click="() => void save(asset)"
                    >Save</Button>
                    <Button variant="secondary" :disabled="busy" @click="editing = null">Cancel</Button>
                  </div>
                </td>
              </tr>
            </template>
            <tr v-if="!loading && assets.length === 0">
              <td colspan="6" class="py-2 text-consoleTextDim">No assets are admitted on this network.</td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>

    <div class="space-y-2">
      <h3 class="font-medium">Recent sessions</h3>
      <div class="overflow-x-auto">
        <table class="w-full text-left text-sm">
          <thead class="text-xs uppercase text-consoleTextDim">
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
            <tr v-for="session in sessions" :key="session.id" class="border-t border-consoleLine">
              <td class="py-2 pr-4 tabular-nums"><code :title="session.id">{{ shortId(session.id) }}</code></td>
              <td class="py-2 pr-4">{{ session.asset_key }}</td>
              <td class="py-2 pr-4">
                {{ session.state }}<span v-if="session.failure_code" class="text-consoleNegative"> · {{ session.failure_code }}</span>
              </td>
              <td class="py-2 pr-4">{{ date(session.opened_at) }}</td>
              <td class="py-2 pr-4">{{ session.completed_at ? date(session.completed_at) : "—" }}</td>
              <td class="py-2 pr-4 tabular-nums" :title="items(session)">
                {{ session.items_total }} <span class="text-consoleTextDim">({{ items(session) }})</span>
              </td>
              <td class="py-2 pr-4">{{ session.created_by }}</td>
            </tr>
            <tr v-if="!loading && sessions.length === 0">
              <td colspan="7" class="py-2 text-consoleTextDim">No sessions yet.</td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { Button, Input } from "@/afcl";
import SweepNow from "./SweepNow.vue";
import { can } from "./can";
import { formatConsoleDateTime } from "./consoleDate";
import {
  loadSweepAssets,
  loadSweepSessions,
  removeSweepPolicy,
  setSweepPolicy,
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
const busy = ref(false);
const editing = ref<string | null>(null);
const draft = ref({ minimum: "", retain: "0" });
const policyError = ref("");
const policyNotice = ref("");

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

function openEditor(asset: SweepAsset) {
  editing.value = asset.id;
  draft.value = { minimum: asset.minimum_sweep_amount ?? "", retain: asset.retain_amount ?? "0" };
  policyError.value = "";
  policyNotice.value = "";
}

/** Nothing is applied optimistically: the table shows what the backend last confirmed. */
async function change(action: () => Promise<unknown>, notice: string) {
  if (busy.value || reason.value.trim() === "") return;
  busy.value = true;
  policyError.value = "";
  policyNotice.value = "";
  try {
    await action();
    editing.value = null;
    policyNotice.value = notice;
  } catch (cause) {
    policyError.value =
      cause instanceof SweepRefusedError
        ? `Refused: ${cause.reason} — ${cause.message}`
        : cause instanceof Error
          ? cause.message
          : "The backend did not accept the change.";
  } finally {
    await loadAssets().catch(() => undefined);
    busy.value = false;
  }
}

const save = (asset: SweepAsset) =>
  change(
    () => setSweepPolicy(asset.id, draft.value.minimum.trim(), draft.value.retain.trim() || "0", reason.value.trim()),
    `${asset.symbol}: policy saved. The backend applies it at its next restart.`,
  );

const remove = (asset: SweepAsset) =>
  change(
    () => removeSweepPolicy(asset.id, reason.value.trim()),
    `${asset.symbol}: no longer swept; the lane stops at its next tick.`,
  );

onMounted(() => {
  if (!networkId()) {
    error.value = "This record has no network id.";
    return;
  }
  void reload();
});
</script>
