<template>
  <!-- An S tile: a muted label, one figure, at most one helper line and two "label, value" rows. -->
  <div class="s-tile">
    <component :is="`h${level}`" :id="headingId" class="s-label">{{ label }}</component>
    <p :class="small ? 's-figure-sm' : 's-figure'">{{ figure }}</p>
    <p v-if="helper" class="s-helper">{{ helper }}</p>
    <dl v-if="rows.length" class="s-pairs">
      <div v-for="row in rows.slice(0, 2)" :key="row.label">
        <dt>{{ row.label }}</dt>
        <dd>{{ row.value }}</dd>
      </div>
    </dl>
  </div>
</template>

<script setup lang="ts">
withDefaults(defineProps<{
  label: string;
  figure: string;
  helper?: string;
  small?: boolean;
  rows?: { label: string; value: string }[];
  level?: 2 | 3;
  headingId?: string;
}>(), { helper: "", small: false, rows: () => [], level: 2, headingId: undefined });
</script>
