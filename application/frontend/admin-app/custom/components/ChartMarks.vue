<template>
  <!-- One Tab stop over the plot: arrows walk the marks, Enter opens one, Escape puts the tooltip away. -->
  <div ref="group" role="group" :aria-label="label" class="s-marks" @mouseleave="hide" @focusout="blur" @keydown="keys">
    <div v-for="(column, c) in columns" :key="c" class="s-marks-col" :style="{ flex: `${column.span ?? 1} 1 0px` }">
      <template v-for="(mark, r) in column.marks" :key="r">
        <a
          v-if="mark.href"
          :href="`${CONSOLE_BASE_URL}${mark.href}`"
          class="s-mark"
          :style="{ flex: rowFlex(r) }"
          :aria-label="mark.label"
          :tabindex="tabOf(c, r)"
          :data-cell="`${c}:${r}`"
          @mouseenter="show(c, r)"
          @focus="show(c, r)"
          @pointerdown="touched($event, c, r)"
          @click="open($event, c, r)"
        ></a>
        <span
          v-else
          role="img"
          class="s-mark s-mark-off"
          :style="{ flex: rowFlex(r) }"
          :aria-label="mark.label"
          :tabindex="tabOf(c, r)"
          :data-cell="`${c}:${r}`"
          @mouseenter="show(c, r)"
          @focus="show(c, r)"
        ></span>
      </template>
    </div>
    <div v-if="tip" class="s-tip" :style="{ left: tip.left, transform: tip.shift }">
      <div aria-hidden="true">
        <div class="s-tip-date">{{ tip.date }}</div>
        <div v-for="line in tip.lines" :key="line">{{ line }}</div>
      </div>
      <!-- On touch the first tap only shows a mark; then this line is the link. -->
      <a
        v-if="tip.href && touch"
        :href="`${CONSOLE_BASE_URL}${tip.href}`"
        tabindex="-1"
        class="s-tip-go s-tip-link"
        @click="go($event, tip.href)"
        >{{ tip.hint }}</a
      >
      <div v-else aria-hidden="true" :class="tip.href ? 's-tip-go' : 's-tip-dead'">{{ tip.hint }}</div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { drawnBy, drawnRange, moveCell, tipPlace, type Cell, type Column } from "../lib/chartMarks";

const props = withDefaults(
  defineProps<{
    label: string;
    columns: Column[];
    /** Each row's share of the plot's height, top first: in above the line, out below it. */
    split?: number[];
  }>(),
  { split: () => [1] },
);
const emit = defineEmits<{ (e: "hover", column: number | null): void; (e: "width", width: number): void }>();

const router = useRouter();
const group = ref<HTMLElement | null>(null);
const active = ref<Cell | null>(null);
const touch = ref(false);
let firstTap = false;

// The Tab stop: the mark shown, else the newest day.
const at = computed<Cell>(() => active.value ?? { column: Math.max(props.columns.length - 1, 0), row: 0 });
// New days (another range, a read every few minutes) put the tooltip away: the mark it named may be gone.
watch(
  () => props.columns,
  () => {
    if (active.value) hide();
  },
);
// The plot's width decides how many days a mark takes (markGroups), so its owner hears each change.
let watcher: ResizeObserver | undefined;
onMounted(() => {
  if (typeof ResizeObserver === "undefined" || !group.value) return;
  watcher = new ResizeObserver(([entry]) => emit("width", entry.contentRect.width));
  watcher.observe(group.value);
});
onBeforeUnmount(() => watcher?.disconnect());
const tabOf = (column: number, row: number) => (column === at.value.column && row === at.value.row ? 0 : -1);
const rowFlex = (row: number) => `${props.split[row] ?? 1} 1 0px`;

function show(column: number, row: number) {
  active.value = { column, row };
  emit("hover", column);
}
function hide() {
  active.value = null;
  emit("hover", null);
}
function blur(event: FocusEvent) {
  if (!group.value?.contains(event.relatedTarget as Node | null)) hide();
}
function keys(event: KeyboardEvent) {
  if (event.key === "Escape") {
    hide();
    return;
  }
  const next = moveCell(at.value, event.key, props.columns);
  if (!next) return;
  event.preventDefault();
  show(next.column, next.row);
  void nextTick(() =>
    group.value?.querySelector<HTMLElement>(`[data-cell="${next.column}:${next.row}"]`)?.focus({ preventScroll: true }),
  );
}
function touched(event: PointerEvent, column: number, row: number) {
  touch.value = event.pointerType === "touch";
  firstTap = touch.value && (active.value?.column !== column || active.value?.row !== row);
}
function open(event: MouseEvent, column: number, row: number) {
  if (firstTap) {
    firstTap = false;
    event.preventDefault();
    show(column, row);
    return;
  }
  go(event, props.columns[column].marks[row].href);
}
// A new tab or window is the browser's; a plain click stays in the console.
function go(event: MouseEvent, href: string) {
  if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  event.preventDefault();
  void router.push(href);
}

const tip = computed(() => {
  const cell = active.value;
  const column = cell ? props.columns[cell.column] : undefined;
  const mark = cell ? column?.marks[cell.row] : undefined;
  if (!cell || !column || !mark) return null;
  // The mark's middle among the drawn days or bars, as the plot draws them.
  const { first, last } = drawnRange(props.columns, cell.column);
  return {
    ...tipPlace((first + last) / 2, drawnBy(props.columns)),
    ...column,
    hint: mark.hint,
    href: mark.href,
  };
});
</script>
