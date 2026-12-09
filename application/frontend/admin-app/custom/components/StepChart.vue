<template>
  <!-- An S chart tile: a muted title, an optional change chip, the step line and at most one helper line. -->
  <figure class="s-tile m-0" :aria-labelledby="titleId">
    <div class="flex min-h-[28px] items-center justify-between gap-4">
      <h3 :id="titleId" class="s-label">{{ title }}</h3>
      <p v-if="chart?.change && showChange" class="s-chip m-0">
        <svg
          width="14"
          height="14"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="2.4"
          stroke-linecap="round"
          stroke-linejoin="round"
          aria-hidden="true"
        >
          <path :d="chart.change.up ? 'M12 19V5M6 11l6-6 6 6' : 'M12 5v14M6 13l6 6 6-6'" />
        </svg>
        <span class="sr-only">{{ chart.change.up ? "Up " : "Down " }}</span>{{ chart.change.text }}
      </p>
    </div>
    <div v-if="chart" class="s-chart">
      <svg
        :viewBox="`0 0 ${CHART_WIDTH} ${CHART_HEIGHT}`"
        preserveAspectRatio="none"
        width="100%"
        :height="CHART_HEIGHT"
        role="img"
        :aria-label="chart.label"
      >
        <path :d="chart.area" fill="rgba(154,167,180,0.07)" stroke="none" />
        <line
          x1="0"
          :x2="CHART_WIDTH"
          y1="183"
          y2="183"
          stroke="#2C3742"
          stroke-width="1"
          vector-effect="non-scaling-stroke"
        />
        <path
          :d="chart.line"
          fill="none"
          stroke="#9AA7B4"
          stroke-width="2"
          stroke-linejoin="round"
          stroke-linecap="round"
          vector-effect="non-scaling-stroke"
        />
      </svg>
      <span class="s-chart-dot" :style="{ top: `${chart.dotTop}px` }" aria-hidden="true"></span>
    </div>
    <p v-else class="s-helper s-foot">{{ empty }}</p>
    <p v-if="helper" class="s-helper s-under">{{ helper }}</p>
  </figure>
</template>

<script setup lang="ts">
import { CHART_HEIGHT, CHART_WIDTH, type StepChart } from "../lib/stepChart";

withDefaults(
  defineProps<{
    title: string;
    chart: StepChart | null;
    titleId: string;
    helper?: string;
    empty?: string;
    showChange?: boolean;
  }>(),
  { helper: "", empty: "Nothing to chart yet", showChange: true },
);
</script>
