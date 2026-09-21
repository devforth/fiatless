<template><Wallets :admin-user="adminUser" deposit /></template>
<script setup lang="ts">
import Wallets from "./Wallets.vue";
defineProps<{ adminUser?: unknown }>();
</script>
