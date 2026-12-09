<template>
  <!-- A sign-in card's head: the step's name as the page's h1, and the two steps as dots. -->
  <div class="fiatless-step-head">
    <h1 class="fiatless-step-title">{{ title }}</h1>
    <ol role="list" aria-label="Progress" class="fiatless-dots">
      <li
        v-for="(dot, index) in stepDots(step)"
        :key="dot.label"
        :aria-current="dot.state === 'now' ? 'step' : undefined"
      >
        <span v-if="index" aria-hidden="true" class="fiatless-dot-line"></span>
        <span aria-hidden="true" class="fiatless-dot" :data-state="dot.state"></span>
        <span class="sr-only">{{ dot.sr }}</span>
      </li>
    </ol>
  </div>
</template>

<script setup lang="ts">
import { stepDots } from "../lib/signIn";

defineProps<{ title: string; step: 1 | 2 }>();
</script>
