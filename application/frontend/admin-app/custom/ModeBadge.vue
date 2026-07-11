<template>
  <span
    class="inline-flex h-7 items-center whitespace-nowrap rounded-md border px-2.5 text-xs font-semibold leading-none"
    :class="badgeClasses"
    :aria-label="`Current mode: ${modeLabel}`"
  >
    <span class="hidden sm:inline font-medium opacity-75">Mode:</span>
    <span class="sm:ml-1">{{ modeLabel }}</span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";

const props = defineProps<{
  meta?: {
    mode?: string;
  };
  adminUser?: unknown;
}>();

const normalizedMode = computed(() =>
  props.meta?.mode?.toLowerCase() === "mainnet" ? "mainnet" : "testnet"
);

const modeLabel = computed(() =>
  normalizedMode.value === "mainnet" ? "Mainnet" : "Testnet"
);

const badgeClasses = computed(() =>
  normalizedMode.value === "mainnet"
    ? "border-green-300 bg-green-100 text-green-800 dark:border-green-700 dark:bg-green-900 dark:text-green-100"
    : "border-yellow-300 bg-yellow-100 text-yellow-800 dark:border-yellow-700 dark:bg-yellow-900 dark:text-yellow-100"
);
</script>
