<template>
  <!-- An S chart tile: its title and switches, each side's total, a bar per day (in above the line, out below) on a
       labelled scale, the unfinished day outlined, and at most one helper line. -->
  <figure class="s-tile m-0" :aria-labelledby="titleId">
    <div class="s-chart-head">
      <div class="s-chart-title">
        <h3 :id="titleId" class="s-label">{{ title }}</h3>
        <p v-if="headline && chart" class="s-chart-total">{{ headline }}</p>
        <p v-if="headlineNote && chart" class="s-muted m-0">{{ headlineNote }}</p>
      </div>
      <slot name="controls" />
    </div>
    <dl v-if="totals && chart" class="s-flow-totals">
      <div v-for="side in totals" :key="side.label">
        <dt>{{ side.label }}</dt>
        <dd class="s-chart-total">{{ side.value }}</dd>
        <dd class="s-muted">{{ side.note }}</dd>
      </div>
    </dl>
    <template v-if="chart">
      <div class="s-chart-row">
        <div class="s-axis s-flow-axis" aria-hidden="true">
          <span v-if="chart.top > 0">{{ axisText(chart.top) }}</span>
          <span v-if="chart.top > 0 && chart.bottom > 0" :style="{ top: `${chart.base - 8}px` }" class="s-flow-zero"
            >0</span
          >
          <span v-if="chart.bottom > 0" class="s-flow-bottom">{{ axisText(chart.bottom) }}</span>
        </div>
        <div class="relative min-w-0 flex-1" :style="{ height: `${FLOW_HEIGHT}px` }">
          <svg
            :viewBox="`0 0 ${FLOW_WIDTH} ${FLOW_HEIGHT}`"
            preserveAspectRatio="none"
            width="100%"
            :height="FLOW_HEIGHT"
            role="img"
            :aria-label="chart.label"
            class="block"
          >
            <rect
              v-if="shown !== null && marks?.[shown]"
              :x="(drawnRange(marks, shown).first * FLOW_WIDTH) / drawnBy(marks)"
              y="0"
              :width="((marks[shown].span ?? 1) * FLOW_WIDTH) / drawnBy(marks)"
              :height="FLOW_HEIGHT"
              fill="#1C242D"
            />
            <path :d="chart.inBars" fill="#9AA7B4" stroke="none" />
            <path :d="chart.outBars" fill="#6B7785" stroke="none" />
            <path
              :d="chart.open"
              fill="none"
              stroke="#9AA7B4"
              stroke-width="1"
              stroke-dasharray="3 2"
              vector-effect="non-scaling-stroke"
            />
            <line
              x1="0"
              :x2="FLOW_WIDTH"
              :y1="chart.base"
              :y2="chart.base"
              stroke="#6B7785"
              stroke-width="1"
              vector-effect="non-scaling-stroke"
            />
          </svg>
          <ChartMarks
            v-if="marks?.length"
            :label="marksLabel"
            :columns="marks"
            :split="split"
            @hover="shown = $event"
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
import { computed, ref } from "vue";
import ChartMarks from "./ChartMarks.vue";
import { drawnBy, drawnRange, type Column } from "../lib/chartMarks";
import { FLOW_HEIGHT, FLOW_WIDTH, type FlowChart } from "../lib/flowBars";

const props = withDefaults(
  defineProps<{
    title: string;
    chart: FlowChart | null;
    titleId: string;
    helper?: string;
    empty?: string;
    /** The figure beside the title, and its count: a chart of one side. */
    headline?: string;
    headlineNote?: string;
    /** Each side's total above the bars: In and Out, with how many moved. */
    totals?: { label: string; value: string; note: string }[];
    /** A scale end as its label. */
    axisText?: (value: number) => string;
    /** The days drawn, oldest first: the first and last are printed under the bars. */
    days?: string[];
    /** A mark a day, or a group of days, for each side, each opening its own list. */
    marks?: Column[];
    marksLabel?: string;
  }>(),
  {
    helper: "",
    empty: "Nothing to chart yet",
    headline: "",
    headlineNote: "",
    totals: undefined,
    axisText: (value: number) => String(value),
    days: () => [],
    marks: undefined,
    marksLabel: "",
  },
);

const emit = defineEmits<{ (e: "plot-width", width: number): void }>();

// The mark a pointer or the keyboard shows: its days or bars are lit. It may outlive its mark by a render, when the plot's
// width turns days into weeks.
const shown = ref<number | null>(null);
// The line splits in from out; either half keeps a 44px target while both sides have bars.
const split = computed(() => {
  const chart = props.chart;
  if (!chart || (props.marks?.[0]?.marks.length ?? 1) < 2) return [1];
  const up = Math.min(Math.max(chart.base, 44), FLOW_HEIGHT - 44);
  return [up, FLOW_HEIGHT - up];
});
const tickText = (day: string) =>
  new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short", timeZone: "UTC" }).format(
    new Date(`${day}T00:00:00Z`),
  );
</script>
