<template>
  <!-- Fixed above the sidebar and the bar on every page; html:has(.console-plate) moves them down (console.css). -->
  <div v-if="plate" class="console-plate" role="note" aria-label="Environment">
    <strong>{{ PLATE.mode }}</strong><span aria-hidden="true">·</span><span>{{ PLATE.note }}</span>
  </div>
  <span class="inline-flex items-center gap-2">
    <span
      v-if="mainnet"
      class="inline-flex h-[22px] items-center whitespace-nowrap rounded-full border px-[9px] text-xs font-medium leading-none"
      :class="TONES.positive.pill"
      >{{ deploymentModeLabel("mainnet") }}</span
    >
    <!-- A phone's bar has room for the page's title and one button (console.css): there the pill is its key alone. -->
    <span
      class="inline-flex h-[22px] items-center whitespace-nowrap rounded-full border px-[9px] text-xs font-medium leading-none"
      :class="TONES.warning.pill"
      role="note"
      :title="SEED_CUSTODY_WARNING"
      :aria-label="SEED_CUSTODY_WARNING"
      ><svg
        class="sm:hidden"
        width="12"
        height="12"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        stroke-width="2.5"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
      >
        <circle cx="7.5" cy="15.5" r="4.5" />
        <path d="M10.7 12.3 20 3M16 7l3 3M13.5 9.5l2 2" /></svg
      ><span class="max-sm:hidden">Seeds on server</span></span
    >
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";

import { TONES } from "../shared/consoleTone";
import {
  PLATE,
  SEED_CUSTODY_WARNING,
  deploymentModeLabel,
  resolveDeploymentMode,
  testnetPlate,
} from "../shared/deploymentMode";

const props = defineProps<{
  meta?: {
    mode?: string;
  };
  adminUser?: unknown;
}>();

// The mode the server sends at run time; testnet's coins are not money, so it carries the plate.
const plate = computed(() => testnetPlate(props.meta));

const mainnet = computed(() => resolveDeploymentMode(props.meta) === "mainnet");
</script>
