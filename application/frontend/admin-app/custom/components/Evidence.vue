<template>
  <!-- The S Details strip: closed at first, one row that opens what lies behind it. -->
  <details class="evidence s-card text-consoleText" :open="open">
    <summary
      class="flex min-h-[56px] cursor-pointer list-none items-center gap-3 px-4 font-semibold hover:bg-consoleRaised"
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
        class="evidence-chevron flex-none text-consoleTextDim"
      >
        <path d="M9.5 6l6 6-6 6" /></svg
      >{{ title }}
    </summary>
    <div class="border-t border-consoleLine px-4 py-3"><slot /></div>
  </details>
</template>

<script setup lang="ts">
withDefaults(defineProps<{ title?: string; open?: boolean }>(), { title: "Chain evidence", open: false });
</script>

<style scoped>
.evidence summary::-webkit-details-marker {
  display: none;
}
.evidence[open] .evidence-chevron {
  transform: rotate(90deg);
}
@media (prefers-reduced-motion: no-preference) {
  .evidence-chevron {
    transition: transform 0.2s;
  }
}
</style>
