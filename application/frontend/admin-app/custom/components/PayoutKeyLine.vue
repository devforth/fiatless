<template>
  <p class="m-0">
    This console cannot create payouts: its API key holds no payouts:write.
    <a :href="consoleKeyLink(runtimeDocsUrl(core.config))" target="_blank" rel="noopener noreferrer" class="s-link"
      >The console's key</a
    >
  </p>
</template>

<script setup lang="ts">
import { useCoreStore } from "@/stores/core";
import { consoleKeyLink } from "../shared/payoutKey";
import { runtimeDocsUrl } from "../shared/runbooks";

const core = useCoreStore();
</script>
