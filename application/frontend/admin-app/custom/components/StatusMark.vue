<template>
  <!-- A 16px icon and a word; a healthy thing is a grey check whose word only a screen reader hears. -->
  <span class="s-state" :class="`s-${tone}`">
    <svg
      width="16"
      height="16"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      stroke-width="2"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path :d="ICONS[icon ?? defaultIcon]" />
    </svg>
    <span v-if="word" :class="{ 'font-semibold': strong }">{{ word }}</span><span v-else class="sr-only">{{
      quiet
    }}</span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";

const ICONS = {
  check: "M5 12.5l4.5 4.5L19 7.5",
  warning: "M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2",
  clock: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM12 7.5V12l3 2",
  cross: "M6 6l12 12M18 6 6 18",
  failed: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6",
  idle: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM8 12h8",
} as const;

const props = withDefaults(
  defineProps<{
    tone?: "good" | "warn" | "bad" | "ok";
    word?: string;
    icon?: keyof typeof ICONS;
    quiet?: string;
    strong?: boolean;
  }>(),
  { tone: "ok", word: "", icon: undefined, quiet: "OK", strong: false },
);

const defaultIcon = computed<keyof typeof ICONS>(() =>
  props.tone === "warn" ? "warning" : props.tone === "bad" ? "cross" : "check",
);
</script>
