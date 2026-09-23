<template>
  <LiveUpdates :topics="['cases']" @change="adminforth.menu.refreshMenuBadges()" />
  <a class="console-skip-link" href="#console-content" @click.prevent="focusContent">Skip to page content</a>
  <nav class="console-header-crumbs" aria-label="Page location">
    <template v-if="route.path !== '/overview'">
      <RouterLink to="/overview">Home</RouterLink>
      <span aria-hidden="true">/</span>
    </template>
    <RouterLink v-if="resourceId && isDetail" :to="`/resource/${resourceId}`">{{ title }}</RouterLink>
    <span v-else class="current" aria-current="page">{{ title }}</span>
    <template v-if="isDetail">
      <span aria-hidden="true">/</span>
      <span class="current" aria-current="page">{{ route.path.includes('/create') ? 'Create' : route.path.includes('/edit/') ? 'Edit' : 'Details' }}</span>
    </template>
  </nav>
</template>

<script setup lang="ts">
import { computed } from 'vue';
import { useRoute } from 'vue-router';
import { useCoreStore } from '@/stores/core';
import adminforth from '@/adminforth';
import LiveUpdates from './LiveUpdates.vue';

const route = useRoute();
const core = useCoreStore();
const resourceId = computed(() => route.path.startsWith('/resource/') ? route.path.split('/')[2] : '');
const isDetail = computed(() => resourceId.value && route.path.split('/').length > 3);
const title = computed(() => resourceId.value
  ? (String(route.name || '').startsWith('/resource/') ? String(route.meta.title) : core.resourceById[resourceId.value]?.label) || resourceId.value
  : route.path === '/overview' ? 'Home' : route.path === '/rates' ? 'Prices' : String(route.meta.title || 'Console'));

function focusContent() {
  const content = document.querySelector<HTMLElement>('.af-content-wrapper');
  if (content) {
    content.id = 'console-content';
    content.tabIndex = -1;
    content.focus();
  }
}
</script>

<style>
.console-header-crumbs { position: absolute; left: 264px; right: 220px; display: flex; align-items: center; gap: 12px; min-width: 0; font-size: 12px; color: #85909C; white-space: nowrap; }
.console-header-crumbs .current { color: #E9EEF4; overflow: hidden; text-overflow: ellipsis; }
.console-header-crumbs a:hover { color: #6BA6FF; }
html:has(.sidebar-collapsed) .console-header-crumbs { left: 96px; }
.console-skip-link { position: fixed; left: 16px; top: -100px; z-index: 100; padding: 10px 16px; border-radius: 4px; background: #6BA6FF; color: #0B1015; }
.console-skip-link:focus { top: 8px; }
@media (max-width: 639px) { .console-header-crumbs, html:has(.sidebar-collapsed) .console-header-crumbs { left: 56px; right: 150px; gap: 8px; } }
</style>
