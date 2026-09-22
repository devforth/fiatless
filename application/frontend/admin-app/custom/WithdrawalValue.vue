<template>
  <span v-if="column.name === 'amount'" class="console-figure inline-flex w-full items-baseline justify-end gap-1.5 whitespace-nowrap text-[13px]" :title="amount.exact">
    <span>{{ amount.text }}<span v-if="amount.truncated" class="text-consoleWarning">…</span></span>
    <span class="text-xs text-consoleTextDim">{{ record._asset_symbol || '' }}</span>
  </span>
  <span v-else class="font-mono text-xs text-consoleTextDim" :title="String(record.destination_address ?? '')">{{ shortAddress(record.destination_address) || '—' }}</span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { AdminForthResourceColumnCommon } from "@/types/Common";
import { shortAddress } from "./addressDisplay";
import { formatAssetAmount } from "./exactDecimal";

const props = defineProps<{ column: AdminForthResourceColumnCommon; record: Record<string, unknown>; resource?: unknown; meta?: unknown; adminUser?: unknown }>();
const amount = computed(() => formatAssetAmount(props.record.amount));
</script>
