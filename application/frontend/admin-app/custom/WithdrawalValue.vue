<template>
  <span v-if="column.name === 'id'" class="font-mono text-xs text-consoleLink" :title="String(record.id)">{{ String(record.id).slice(0, 8) }}</span>
  <span v-else-if="column.name === 'amount'" class="console-figure inline-flex w-full items-baseline justify-end gap-1.5 whitespace-nowrap text-[13px]" :title="amount.exact">
    <span>{{ amount.text }}<span v-if="amount.truncated" class="text-consoleWarning">…</span></span>
    <span class="text-xs text-consoleTextDim">{{ record._asset_symbol || 'asset unavailable' }}</span>
  </span>
  <span v-else-if="column.name === 'destination_address'" class="font-mono text-xs text-consoleTextDim" :title="String(record.destination_address ?? '')">{{ shortAddress(record.destination_address) || '—' }}</span>
  <template v-else-if="column.name === 'tx_hash'">
    <TransactionHash v-if="record.tx_hash" :record="record" :column="column" :resource="resource" />
    <span v-else class="text-xs text-consoleTextDim">{{ view.chainProof }}</span>
  </template>
  <span v-else-if="reason" class="block max-w-[260px] truncate text-xs" :class="view.tone === 'negative' ? 'text-consoleNegative' : 'text-consoleTextDim'" :title="view.why || reason">{{ reason }}</span>
  <span v-else class="text-consoleTextFaint">—</span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { AdminForthResourceColumnCommon, AdminForthResourceCommon } from "@/types/Common";
import TransactionHash from "./TransactionHash.vue";
import { shortAddress } from "./addressDisplay";
import { formatAssetAmount } from "./exactDecimal";
import { withdrawalView } from "./withdrawalState";

const props = defineProps<{ column: AdminForthResourceColumnCommon; record: Record<string, unknown>; resource: AdminForthResourceCommon }>();
const amount = computed(() => formatAssetAmount(props.record.amount));
const view = computed(() => withdrawalView(props.record));
const reason = computed(() => {
  if (props.record.failure_code === "attempts_exhausted") return `Gave up after ${props.record.attempt_count} attempts`;
  if (props.record.failure_code === "insufficient_balance") return "Not enough confirmed balance";
  if (view.value.shortWhy) return view.value.shortWhy;
  return typeof props.record.last_error === "string" ? props.record.last_error : "";
});
</script>
