<template>
  <!-- An S chart tile: its title and figure first, the step line on a zoomed axis with both ends printed, the first and
       last day under it, and at most one helper line. -->
  <figure class="s-tile m-0" :aria-labelledby="titleId">
    <div class="s-chart-head">
      <div class="s-chart-title">
        <h3 :id="titleId" class="s-label">{{ title }}</h3>
        <p v-if="total && chart" class="s-chart-total">{{ total }}</p>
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
      <slot name="controls" />
    </div>
    <template v-if="chart">
      <div class="s-chart-row">
        <div class="s-axis" aria-hidden="true">
          <span>{{ axisText(chart.axis.hi) }}</span>
          <span>{{ axisText(chart.axis.lo) }}</span>
        </div>
        <div class="s-chart">
          <svg
            :viewBox="`0 0 ${CHART_WIDTH} ${CHART_HEIGHT}`"
            preserveAspectRatio="none"
            width="100%"
            :height="CHART_HEIGHT"
            role="img"
            :aria-label="chart.label"
          >
            <line x1="0" :x2="CHART_WIDTH" y1="8" y2="8" class="s-grid-line" vector-effect="non-scaling-stroke" />
            <line x1="0" :x2="CHART_WIDTH" y1="176" y2="176" class="s-grid-line" vector-effect="non-scaling-stroke" />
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
          <template v-if="shown !== null">
            <span class="s-chart-rule" :style="{ left: middle(shown) }" aria-hidden="true"></span>
            <span
              class="s-chart-dot"
              :style="{ left: middle(shown), top: `${chart.ys[shown]}px` }"
              aria-hidden="true"
            ></span>
          </template>
          <span v-else class="s-chart-dot" :style="{ top: `${chart.dotTop}px` }" aria-hidden="true"></span>
          <ChartMarks
            v-if="marks && drawnBy(marks) === chart.ys.length"
            :label="marksLabel"
            :columns="marks"
            @hover="shown = $event === null ? null : drawnRange(marks, $event).last"
            @width="emit('plot-width', $event)"
          />
        </div>
      </div>
      <div v-if="days.length > 1" class="s-ticks" aria-hidden="true">
        <span>{{ tickText(days[0]) }}</span>
        <span>{{ tickText(days[days.length - 1]) }}</span>
      </div>
    </template>
    <p v-else class="s-helper s-foot">{{ empty }}</p>
    <p v-if="helper" class="s-helper s-under">{{ helper }}</p>
  </figure>
</template>

<script setup lang="ts">
import { ref } from "vue";
import ChartMarks from "./ChartMarks.vue";
import { drawnBy, drawnRange, type Column } from "../lib/chartMarks";
import { CHART_HEIGHT, CHART_WIDTH, type StepChart } from "../lib/stepChart";

const props = withDefaults(
  defineProps<{
    title: string;
    chart: StepChart | null;
    titleId: string;
    helper?: string;
    empty?: string;
    showChange?: boolean;
    /** The figure beside the title: the newest day's. */
    total?: string;
    /** An axis end as its label: "$16k", "9,120 USDT". */
    axisText?: (value: number) => string;
    /** The days drawn, oldest first: the first and last are printed under the plot. */
    days?: string[];
    /** A mark a day or a group of days, each opening its list: the one rule of every chart. */
    marks?: Column[];
    marksLabel?: string;
  }>(),
  {
    helper: "",
    empty: "Nothing to chart yet",
    showChange: true,
    total: "",
    axisText: (value: number) => String(value),
    days: () => [],
    marks: undefined,
    marksLabel: "",
  },
);

const emit = defineEmits<{ (e: "plot-width", width: number): void }>();

// The day a pointer or the keyboard shows, a mark's last: its hairline and dot.
const shown = ref<number | null>(null);
const middle = (day: number) => `${(((day + 0.5) / (props.chart?.ys.length || 1)) * 100).toFixed(2)}%`;
const tickText = (day: string) =>
  new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short", timeZone: "UTC" }).format(
    new Date(`${day}T00:00:00Z`),
  );
</script>
