<template>
  <span
    class="inline-flex h-[22px] items-center whitespace-nowrap rounded-full border px-[9px] text-xs font-medium leading-none"
    :class="badgeClasses"
    :aria-label="`Current mode: ${modeLabel}`"
  >
    <span class="hidden sm:inline font-medium opacity-75">Mode:</span>
    <span class="sm:ml-1">{{ modeLabel }}</span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";

import { TONES } from "./consoleTone";
import { deploymentModeLabel, resolveDeploymentMode } from "./deploymentMode";

const props = defineProps<{
  meta?: {
    mode?: string;
  };
  adminUser?: unknown;
}>();

const normalizedMode = computed(() => resolveDeploymentMode(props.meta));

const modeLabel = computed(() => deploymentModeLabel(normalizedMode.value));

// The console's pill vocabulary, not a second set of greens and yellows.
//
// A mode pill deliberately carries NO leading dot, which is the one thing that
// tells it apart from a transaction state at a glance: a dot means "this is
// the condition of a thing", and a deployment mode is not a condition of
// anything on the page.
//
// Mainnet is the positive tone and testnet the warning tone, which reads
// backwards for a second until you remember what this badge is for: it is the
// answer to "is this real money?", and on a testnet console every figure on
// every screen is play money. The warning is the true statement.
const badgeClasses = computed(() =>
  normalizedMode.value === "mainnet" ? TONES.positive.pill : TONES.warning.pill
);
</script>
