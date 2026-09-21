<template>
  <div>
    <span v-if="stale" class="inline-flex h-[22px] items-center gap-1.5 whitespace-nowrap rounded-full border border-pillWarningEdge bg-pillWarningFill px-[9px] text-xs font-semibold text-consoleWarning">
      <span class="h-[5px] w-[5px] rounded-full bg-consoleWarning" aria-hidden="true"></span>No answer
    </span>
    <TransactionState v-else :record="record" :column="column" :resource="resource" />
    <p v-if="stale" class="mt-1 text-xs text-consoleTextDim">Scanner is stale · <a :href="syncHref" class="text-consoleLink hover:underline" @click.stop>open Chain Sync</a></p>
    <p v-else-if="record.state === 'reverted'" class="mt-1 text-xs text-consoleTextDim">{{ record.block_position ? `Block ${record.block_position} replaced` : 'Removed from the canonical chain' }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { AdminForthResourceColumnCommon, AdminForthResourceCommon } from "@/types/Common";
import TransactionState from "./TransactionState.vue";
import { foreignKeyOf } from "./addressDisplay";
import { CONSOLE_BASE_URL } from "./consoleUrl";

const props = defineProps<{ column: AdminForthResourceColumnCommon; record: Record<string, unknown>; resource: AdminForthResourceCommon }>();
const stale = computed(() => (props.record.scanner_stale === true || props.record.scanner_stale === "true") && ["detected", "confirming"].includes(String(props.record.state)));
const syncHref = computed(() => {
  const id = foreignKeyOf(props.record, "blockchain_id");
  return `${CONSOLE_BASE_URL}/resource/chain_sync_checkpoints${id ? `?filter__blockchain_id__eq=${encodeURIComponent(JSON.stringify(id))}` : ""}`;
});
</script>
