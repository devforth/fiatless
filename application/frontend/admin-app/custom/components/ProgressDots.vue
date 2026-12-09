<template>
  <!-- Steps as dots on a line: done is filled, now is a ring with a centre, to do is a grey ring; each says so in words. -->
  <ol class="s-steps" :aria-label="label">
    <li
      v-for="(step, at) in steps"
      :key="step.label"
      class="s-step"
      :data-state="step.state"
      :aria-current="step.state === 'now' ? 'step' : undefined"
    >
      <span class="s-step-dot" aria-hidden="true"></span>
      <span v-if="at < steps.length - 1" class="s-step-line" aria-hidden="true"></span>
      <span class="sr-only"
        >Step {{ at + 1 }} of {{ steps.length }},
        {{ step.state === "done" ? "done" : step.state === "now" ? "now" : "to do" }}: {{ step.label }}</span
      >
    </li>
  </ol>
</template>

<script setup lang="ts">
defineProps<{ label: string; steps: { label: string; state: "done" | "now" | "todo" }[] }>();
</script>
