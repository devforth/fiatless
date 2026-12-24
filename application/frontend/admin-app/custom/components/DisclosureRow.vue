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
        ><ChainDot :chain="chain" /><span class="min-w-0">{{ name }}</span
        ><span v-if="trend" class="sr-only">, {{ trend }}</span
        ><span v-if="spark" class="s-spark" aria-hidden="true"
          ><svg viewBox="0 0 100 28" preserveAspectRatio="none" width="100%" height="28">
            <path
              :d="spark"
              fill="none"
              stroke="#9AA7B4"
              stroke-width="1.5"
              vector-effect="non-scaling-stroke"
            /></svg></span
      ></span>
      <StatusMark :tone="tone" :word="word" />
      <span class="s-value"
        ><span class="sr-only">{{ valueLabel }}: </span>{{ value }}</span
      >
      <Icon :name="open ? 'up' : 'down'" class="s-chevron" />
    </button>
    <div v-if="open" :id="panelId" class="s-panel"><slot /></div>
  </li>
</template>

<script setup lang="ts">
import Icon from "./Icon.vue";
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
    /** The row's line over the chart's days, on the scale every row shares. */
    spark?: string;
    /** What the line says in words ("up 40% in 30 days"), for a screen reader. */
    trend?: string;
  }>(),
  { word: "", tone: "ok", valueLabel: "In custody", spark: "", trend: "" },
);

const emit = defineEmits<{ (e: "toggle"): void }>();
</script>
