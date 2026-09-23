<template><LiveUpdates :topics="topics" @change="refresh" /></template>

<script setup lang="ts">
import adminforth from "@/adminforth";
import LiveUpdates from "./LiveUpdates.vue";
import type { LiveTopic } from "./liveTopics";

// List-page injection for AdminForth's own lists: reloads the rows in place when a topic moves.
const props = defineProps<{ meta?: { topics?: LiveTopic[] } }>();
const topics = props.meta?.topics ?? [];

async function refresh(): Promise<void> {
  await adminforth.list.silentRefresh();
}
</script>
