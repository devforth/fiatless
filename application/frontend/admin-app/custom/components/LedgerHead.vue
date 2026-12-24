<template>
  <!-- A table's head row: muted heads, the sortable ones buttons that say how they sort. -->
  <div role="rowgroup">
    <div role="row" class="ledger-grid ledger-head">
      <span
        v-for="head in heads"
        :key="head.label"
        role="columnheader"
        :aria-sort="head.field ? sortOf(head.field) : undefined"
        :class="{ 's-end': head.end }"
      >
        <button v-if="head.field" type="button" class="ledger-sort" @click="emit('sort', head.field)">
          <span>{{ head.label }}</span>
          <Icon
            v-if="sort.field === head.field"
            :name="sort.up ? 'arrowUp' : 'arrowDown'"
            :size="14"
            class="flex-none"
          />
        </button>
        <template v-else>{{ head.label }}</template>
      </span>
      <span aria-hidden="true"></span>
    </div>
  </div>
</template>

<script setup lang="ts">
import Icon from "./Icon.vue";

const props = defineProps<{
  heads: { label: string; field: string | null; end?: boolean }[];
  sort: { field: string; up: boolean };
}>();
const emit = defineEmits<{ (e: "sort", field: string): void }>();

const sortOf = (field: string) => (props.sort.field === field ? (props.sort.up ? "ascending" : "descending") : "none");
</script>
