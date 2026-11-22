<template>
  <span class="inline-flex items-center gap-2">
    <span
      class="inline-flex h-[22px] items-center whitespace-nowrap rounded-full border px-[9px] text-xs font-medium leading-none"
      :class="badgeClasses"
      :title="plate ? TESTNET_PRICES : undefined"
    >
      <template v-if="plate">{{ plate }}</template>
      <template v-else>
        <span class="hidden sm:inline font-medium opacity-75">Mode:</span>
        <span class="sm:ml-1">{{ modeLabel }}</span>
      </template>
    </span>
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
import { TESTNET_PRICES, deploymentModeLabel, resolveDeploymentMode, seedCustodyWarning, testnetPlate } from "./deploymentMode";

const props = defineProps<{
  meta?: {
    mode?: string;
  };
  adminUser?: unknown;
}>();

const normalizedMode = computed(() => resolveDeploymentMode(props.meta));

const modeLabel = computed(() => deploymentModeLabel(normalizedMode.value));

// The header's plate on every page: testnet's dollars are mainnet prices on coins that are not money.
const plate = computed(() => testnetPlate(props.meta));

const custody = computed(() => seedCustodyWarning(props.meta));

// No dot: that is what tells a mode from a state. Testnet takes the warning tone because its money is not real.
const badgeClasses = computed(() =>
  normalizedMode.value === "mainnet" ? TONES.positive.pill : TONES.warning.pill
);
</script>
