<template>
  <!-- Under the menu, on signed-in pages only: AdminForth sends the sidebar's injections to no one before sign-in. -->
  <p class="mx-3 mt-6 text-xs text-consoleTextDim">Fiatless {{ meta?.version || "dev" }}</p>
</template>

<script setup lang="ts">
// The release the image was built from (FIATLESS_VERSION); a console run from source says dev.
defineProps<{ meta?: { version?: string } }>();
</script>
