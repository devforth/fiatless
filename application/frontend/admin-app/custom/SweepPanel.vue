<template>
  <!-- Outside the section: it renders only once there is a sweep, and the first one arrives by this signal. -->
  <LiveUpdates :topics="['sweeps']" @change="reload" />
  <section v-if="error || sessions.length" class="space-y-2" aria-labelledby="sweeps-heading">
    <h2 id="sweeps-heading" class="text-base font-semibold">Recent sweeps</h2>
    <p v-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <div v-if="sessions.length" class="overflow-x-auto">
      <table class="w-full text-left text-sm">
        <thead class="text-xs uppercase text-consoleTextDim">
          <tr>
            <th class="py-2 pr-4">Asset</th>
            <th class="py-2 pr-4">Status</th>
            <th class="py-2 pr-4">Settled</th>
            <th class="py-2">Opened</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="session in sessions.slice(0, 5)" :key="session.id" class="border-t border-consoleLine">
            <td class="py-2 pr-4">{{ symbols?.[session.chain_asset_id] ?? session.asset_key }}</td>
            <td class="py-2 pr-4" :title="session.failure_code ?? undefined" :class="session.failure_code ? 'text-consoleNegative' : ''">{{ session.state }}</td>
            <td class="py-2 pr-4 tabular-nums" :title="breakdown(session)">{{ session.items_settled }}/{{ session.items_total }}</td>
            <td class="py-2 text-consoleTextDim">{{ formatConsoleDateTime(session.opened_at) }}</td>
          </tr>
        </tbody>
      </table>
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
