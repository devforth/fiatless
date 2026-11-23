<template>
  <span class="inline-flex items-center gap-2.5 whitespace-nowrap text-consoleText">
    <ChainDot :chain="name" small />
    <span>{{ networkTitle(name, network) }}</span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import ChainDot from "./ChainDot.vue";
import { networkTitle } from "./chainHue";

const props = defineProps<{ record: Record<string, unknown> }>();
const name = computed(() => {
  if (typeof props.record._chain_name === "string") return props.record._chain_name;
  const value = props.record.blockchain_id;
  const label = typeof value === "object" && value !== null ? (value as { label?: unknown }).label : value;
  return typeof label === "string" ? label.replace(/^🔗\s*/, "") : "Unavailable";
});
const network = computed(() => typeof props.record._chain_network === "string" ? props.record._chain_network : "");
</script>
