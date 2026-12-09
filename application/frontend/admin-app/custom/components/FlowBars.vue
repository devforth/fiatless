<template>
  <!-- An S chart tile: a muted title, a bar per day (in above the line, out below), at most one helper line. -->
  <figure class="s-tile m-0" :aria-labelledby="titleId">
    <div class="flex min-h-[28px] items-center">
      <h3 :id="titleId" class="s-label">{{ title }}</h3>
    </div>
    <div v-if="chart" class="relative mt-auto" :style="{ height: `${FLOW_HEIGHT}px` }">
      <svg
        :viewBox="`0 0 ${FLOW_WIDTH} ${FLOW_HEIGHT}`"
        preserveAspectRatio="none"
        width="100%"
        :height="FLOW_HEIGHT"
        role="img"
        :aria-label="chart.label"
        class="block"
      >
        <path :d="chart.inBars" fill="#9AA7B4" stroke="none" />
        <path :d="chart.outBars" fill="#9AA7B4" stroke="none" />
        <line
          x1="0"
          :x2="FLOW_WIDTH"
          :y1="chart.base"
          :y2="chart.base"
          stroke="#2C3742"
          stroke-width="1"
          vector-effect="non-scaling-stroke"
        />
      </svg>
      <span class="s-muted absolute left-0 top-0" aria-hidden="true">In</span>
      <span class="s-muted absolute bottom-0 left-0" aria-hidden="true">Out</span>
    </div>
    <p v-else class="s-helper s-foot">{{ empty }}</p>
    <p v-if="helper" class="s-helper s-under">{{ helper }}</p>
  </figure>
</template>

<script setup lang="ts">
import { FLOW_HEIGHT, FLOW_WIDTH, type FlowChart } from "../lib/flowBars";

withDefaults(
  defineProps<{
    title: string;
    chart: FlowChart | null;
    titleId: string;
    helper?: string;
    empty?: string;
  }>(),
  { helper: "", empty: "Nothing to chart yet" },
);
</script>
