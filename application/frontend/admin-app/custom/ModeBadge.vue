<template>
  <!-- Fixed above the sidebar and the bar on every page; html:has(.console-plate) moves them down (console.css). -->
  <div v-if="plate" class="console-plate" role="note" aria-label="Environment">
    <strong>{{ PLATE.mode }}</strong><span aria-hidden="true">·</span><span>{{ PLATE.note }}</span>
  </div>
  <span v-if="mainnet || custody" class="inline-flex items-center gap-2">
    <span
      v-if="mainnet"
      class="inline-flex h-[22px] items-center whitespace-nowrap rounded-full border px-[9px] text-xs font-medium leading-none"
      :class="TONES.positive.pill"
    >{{ deploymentModeLabel('mainnet') }}</span>
    <span
      v-if="custody"
      class="inline-flex h-[22px] items-center whitespace-nowrap rounded-full border px-[9px] text-xs font-medium leading-none"
      :class="TONES.warning.pill"
      role="note"
      :title="custody"
      :aria-label="custody"
    >Seeds on server</span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";

import { TONES } from "./consoleTone";
import { PLATE, deploymentModeLabel, resolveDeploymentMode, seedCustodyWarning, testnetPlate } from "./deploymentMode";

const props = defineProps<{
  meta?: {
    mode?: string;
  };
  adminUser?: unknown;
}>();

// The mode the server sends at run time; testnet's coins are not money, so it carries the plate.
const plate = computed(() => testnetPlate(props.meta));

const mainnet = computed(() => resolveDeploymentMode(props.meta) === "mainnet");

const custody = computed(() => seedCustodyWarning(props.meta));
</script>
