<template>
  <span class="inline-flex items-center gap-2 whitespace-nowrap text-[13px] text-consoleText">
    <img v-if="logo" :src="logo" alt="" class="h-4 w-4 shrink-0 object-contain" />
    <span>{{ name }}<span v-if="network" class="ml-1 text-consoleTextDim">{{ network }}</span></span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { CHAIN_LOGO_ANNOTATION } from "./addressDisplay";
import { chainLogoSrc } from "./chainLogo";

const props = defineProps<{ record: Record<string, unknown> }>();
const logo = computed(() => chainLogoSrc(props.record[CHAIN_LOGO_ANNOTATION]));
const name = computed(() => {
  if (typeof props.record._chain_name === "string") return props.record._chain_name;
  const value = props.record.blockchain_id;
  const label = typeof value === "object" && value !== null ? (value as { label?: unknown }).label : value;
  return typeof label === "string" ? label.replace(/^🔗\s*/, "") : "Unavailable";
});
const network = computed(() => typeof props.record._chain_network === "string" ? props.record._chain_network.toLowerCase() : "");
</script>
