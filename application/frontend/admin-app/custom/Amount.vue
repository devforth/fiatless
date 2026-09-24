<template>
  <!-- Unknown is a dash, never 0; the exact value is in the tooltip. -->
  <span v-if="value === null" class="text-consoleTextFaint" title="Not available">—</span>
  <span v-else class="console-figure whitespace-nowrap" :title="amount.exact">{{ amount.text }}{{ amount.truncated ? "…" : "" }}</span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { formatAssetAmount } from "./exactDecimal";

const props = withDefaults(defineProps<{ value?: string | null }>(), { value: null });
const amount = computed(() => formatAssetAmount(props.value));
</script>
