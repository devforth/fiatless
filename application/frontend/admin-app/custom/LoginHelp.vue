<template>
  <!-- There is no self-service reset: the answer is whom to ask, behind one link (S-Login). -->
  <p class="login-help">
    <button type="button" class="s-link" :aria-expanded="open ? 'true' : 'false'" aria-controls="login-help" @click="open = !open">Forgot password?</button>
    <span v-if="open" id="login-help" class="s-muted">Ask an admin</span>
  </p>
</template>

<script setup lang="ts">
import { ref } from "vue";

const open = ref(false);
</script>
