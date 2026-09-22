<template>
  <div class="p-6 text-consoleText"><PageHeader :title="title" /></div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useRoute } from "vue-router";
import PageHeader from "./PageHeader.vue";

const route = useRoute();
const title = computed(() => (route.meta.resourceId === "payments" ? "Payment" : "Movement"));
</script>
