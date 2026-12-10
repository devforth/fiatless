<template>
  <!-- Text nodes and anchors only: a backend's text is never markup. -->
  <template v-for="(part, index) in parts" :key="index"
    ><a v-if="part.href" :href="part.href" target="_blank" rel="noopener noreferrer" class="s-link s-link-text">{{
      part.text
    }}</a
    ><template v-else>{{ part.text }}</template></template
  >
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useCoreStore } from "@/stores/core";
import { docsParts } from "../shared/docsLinks";
import { runtimeDocsUrl } from "../shared/runbooks";

const props = defineProps<{ text: string }>();
const core = useCoreStore();
const parts = computed(() => docsParts(props.text, runtimeDocsUrl(core.config)));
</script>
