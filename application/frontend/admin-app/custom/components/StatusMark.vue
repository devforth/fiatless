<template>
  <!-- A 16px icon and a word; a healthy thing is a grey check whose word only a screen reader hears. -->
  <span class="s-state" :class="`s-${tone}`">
    <Icon :name="icon ?? defaultIcon" />
    <span v-if="word" :class="{ 'font-semibold': strong }">{{ word }}</span><span v-else class="sr-only">{{
      quiet
    }}</span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import Icon, { type IconName } from "./Icon.vue";

const props = withDefaults(
  defineProps<{
    tone?: "good" | "warn" | "bad" | "ok";
    word?: string;
    icon?: IconName;
    quiet?: string;
    strong?: boolean;
  }>(),
  { tone: "ok", word: "", icon: undefined, quiet: "OK", strong: false },
);

const defaultIcon = computed<IconName>(() =>
  props.tone === "warn" ? "warning" : props.tone === "bad" ? "cross" : "check",
);
</script>
