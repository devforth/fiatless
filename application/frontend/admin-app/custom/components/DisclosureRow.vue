<template>
  <!-- A row that opens a strip under it (one open at a time, the parent decides): values left, a link and a button right. -->
  <li class="s-rule">
    <button
      type="button"
      class="s-row s-grid s-ngrid"
      :aria-expanded="open ? 'true' : 'false'"
      :aria-controls="panelId"
      @click="emit('toggle')"
    >
      <span class="s-name"
        ><ChainDot :chain="chain" /><span class="min-w-0">{{ name }}</span></span
      >
      <StatusMark :tone="tone" :word="word" />
      <span class="s-value"
        ><span class="sr-only">{{ valueLabel }}: </span>{{ value }}</span
      >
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
        class="s-chevron"
      >
        <path :d="open ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
      </svg>
    </button>
    <div v-if="open" :id="panelId" class="s-panel"><slot /></div>
  </li>
</template>

<script setup lang="ts">
import ChainDot from "./ChainDot.vue";
import StatusMark from "./StatusMark.vue";

withDefaults(
  defineProps<{
    panelId: string;
    open: boolean;
    name: string;
    chain: string;
    word?: string;
    tone?: "good" | "warn" | "bad" | "ok";
    value: string;
    valueLabel?: string;
  }>(),
  { word: "", tone: "ok", valueLabel: "In custody" },
);

const emit = defineEmits<{ (e: "toggle"): void }>();
</script>
