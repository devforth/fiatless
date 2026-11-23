<template>
  <!-- Outside the section: it renders only once there is a sweep, and the first one arrives by this signal. -->
  <LiveUpdates :topics="['sweeps']" @change="reload" />
  <section v-if="error || sessions.length" aria-labelledby="sweeps-heading">
    <h3 id="sweeps-heading" class="m-0 px-3 pb-2 pt-4 text-sm font-semibold">Recent sweeps</h3>
    <p v-if="error" role="alert" class="s-bad m-0 px-3 pb-2">{{ error }}</p>
    <div v-if="sessions.length" role="table" aria-labelledby="sweeps-heading">
      <div role="rowgroup">
        <div role="row" class="sweep-row s-muted">
          <span role="columnheader">Asset</span>
          <span role="columnheader">Status</span>
          <span role="columnheader">Settled</span>
          <span role="columnheader">Opened</span>
        </div>
      </div>
      <div role="rowgroup">
        <div v-for="session in sessions.slice(0, 5)" :key="session.id" role="row" class="sweep-row border-t border-consoleLine">
          <span role="cell" class="font-semibold">{{ symbols?.[session.chain_asset_id] ?? session.asset_key }}</span>
          <span role="cell" :title="session.failure_code ?? undefined" :class="{ 's-bad': session.failure_code }">{{ session.state }}</span>
          <span role="cell" class="s-num" :title="breakdown(session)">{{ session.items_settled }}/{{ session.items_total }}</span>
          <span role="cell" class="s-muted">{{ formatConsoleDateTime(session.opened_at) }}</span>
        </div>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { onMounted, ref } from "vue";
import { formatConsoleDateTime } from "./consoleDate";
import { loadSweepSessions, type SweepSession } from "./sweeps";
import LiveUpdates from "./LiveUpdates.vue";

const props = defineProps<{ networkId: string; symbols?: Record<string, string> }>();

const sessions = ref<SweepSession[]>([]);
const error = ref("");

const breakdown = (session: SweepSession) =>
  `${session.items_queued} queued, ${session.items_reserved} reserved, ${session.items_settled} settled, ${session.items_skipped} skipped`;

async function reload() {
  try {
    sessions.value = (await loadSweepSessions(props.networkId)).sessions;
    error.value = "";
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not read the sweeps.";
  }
}

defineExpose({ reload });
onMounted(reload);
</script>

<style scoped>
.sweep-row { display: grid; grid-template-columns: minmax(0, .8fr) minmax(0, 1fr) minmax(0, .6fr) minmax(0, 1.4fr); gap: 12px; align-items: center; min-height: 44px; padding: 0 12px; }
</style>
