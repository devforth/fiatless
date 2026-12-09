<template>
  <!-- Outside the section: it renders only once there is a sweep, and the first one arrives by this signal. -->
  <LiveUpdates :topics="['sweeps']" @change="reload" />
  <section v-if="error || rows.length" aria-labelledby="sweeps-heading">
    <h3 id="sweeps-heading" class="m-0 px-3 pb-2 pt-4 text-sm font-semibold">Recent sweeps</h3>
    <p v-if="error" role="alert" class="s-bad m-0 px-3 pb-2">{{ error }}</p>
    <div v-if="rows.length" role="table" aria-labelledby="sweeps-heading">
      <div role="rowgroup">
        <div role="row" class="sweep-row sweep-head s-muted">
          <span role="columnheader">Asset</span>
          <span role="columnheader">Status</span>
          <span role="columnheader" class="sweep-num">Amount</span>
          <span role="columnheader">When</span>
        </div>
      </div>
      <div role="rowgroup">
        <div v-for="row in shown" :key="row.id" role="row" class="sweep-row border-t border-consoleLine">
          <span role="cell" class="font-semibold">{{ row.what }}</span>
          <span role="cell" :title="row.mark.reason || undefined">
            <StatusMark :tone="row.mark.tone" :icon="row.mark.icon" :word="row.mark.word" />
            <span v-if="row.mark.reason" class="sweep-reason s-muted">{{ row.mark.reason }}</span>
          </span>
          <span role="cell" class="sweep-num">{{ row.amount }}</span>
          <span role="cell" class="s-muted">{{ formatConsoleDateTime(row.at) }}</span>
        </div>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { holding } from "../lib/networkPage";
import { loadSweeps, sweepMark, sweepWhat, type SweepRow } from "../shared/sweeps";
import LiveUpdates from "./LiveUpdates.vue";
import StatusMark from "./StatusMark.vue";

const props = defineProps<{ networkId: string }>();

const rows = ref<SweepRow[]>([]);
const error = ref("");

// The five newest; a top-up names the sweep it pays for from the whole page.
const shown = computed(() =>
  rows.value.slice(0, 5).map((row) => ({
    id: row.id,
    what: sweepWhat(row, rows.value),
    mark: sweepMark(row),
    amount: holding(row.amount, row.symbol),
    at: row.completed_at ?? row.created_at,
  })),
);

async function reload() {
  try {
    rows.value = (await loadSweeps(props.networkId)).sweeps;
    error.value = "";
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not read the sweeps.";
  }
}

defineExpose({ reload });
onMounted(reload);
</script>

<style scoped>
.sweep-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1.2fr) minmax(0, 0.8fr) minmax(0, 1.2fr);
  gap: 12px;
  align-items: center;
  min-height: 44px;
  padding: 0 12px;
}
.sweep-num {
  text-align: right;
  font-variant-numeric: tabular-nums;
}
.sweep-reason {
  display: block;
  font-size: 12px;
  line-height: 16px;
}
/* A phone's row: what and its amount, then its status and when; the heads stay for a screen reader alone. */
@media (max-width: 639px) {
  .sweep-row {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-areas: "what amount" "state when";
    gap: 2px 12px;
    padding: 8px 12px;
  }
  .sweep-row > :nth-child(1) {
    grid-area: what;
  }
  .sweep-row > :nth-child(2) {
    grid-area: state;
  }
  .sweep-row > :nth-child(3) {
    grid-area: amount;
  }
  .sweep-row > :nth-child(4) {
    grid-area: when;
    text-align: right;
  }
  .sweep-head {
    position: absolute;
    width: 1px;
    height: 1px;
    min-height: 0;
    padding: 0;
    overflow: hidden;
    clip-path: inset(50%);
    white-space: nowrap;
  }
}
</style>
