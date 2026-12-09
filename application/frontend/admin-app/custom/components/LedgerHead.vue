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
          <svg
            v-if="sort.field === head.field"
            width="14"
            height="14"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
            aria-hidden="true"
            class="flex-none"
          >
            <path :d="sort.up ? 'M12 19V5M6 11l6-6 6 6' : 'M12 5v14M6 13l6 6 6-6'" />
          </svg>
        </button>
        <template v-else>{{ head.label }}</template>
      </span>
      <span aria-hidden="true"></span>
    </div>
  </div>
</template>

<script setup lang="ts">
const props = defineProps<{
  heads: { label: string; field: string | null; end?: boolean }[];
  sort: { field: string; up: boolean };
}>();
const emit = defineEmits<{ (e: "sort", field: string): void }>();

const sortOf = (field: string) => (props.sort.field === field ? (props.sort.up ? "ascending" : "descending") : "none");
</script>
