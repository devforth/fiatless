<template>
  <!-- A chain's hue as a round dot before its name: 10px in lists, 8px in tables. Never alone, never a status. -->
  <span class="s-dot" :class="[chainDot(chain), { 's-dot-sm': small }]" aria-hidden="true"></span>
</template>

<script setup lang="ts">
import { chainDot } from "../shared/chainHue";

withDefaults(defineProps<{ chain: string; small?: boolean }>(), { small: false });
</script>
