<template>
  <LiveUpdates :topics="['cases']" @change="adminforth.menu.refreshMenuBadges()" />
  <a class="console-skip-link" href="#console-content" @click.prevent="focusContent">Skip to page content</a>
  <nav ref="crumbs" class="console-header-crumbs" aria-label="Page location">
    <template v-if="route.path !== '/overview'">
      <RouterLink to="/overview" class="home">Home</RouterLink>
      <span aria-hidden="true" class="home">/</span>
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
import { computed, onBeforeUnmount, onMounted, ref } from 'vue';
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

// The crumbs end where the header's controls begin; badges, the assistant's button and its docked panel move that edge.
const crumbs = ref<HTMLElement>();
let fit: ResizeObserver | undefined;
onMounted(() => {
  const nav = crumbs.value!;
  const controls = nav.parentElement!;
  fit = new ResizeObserver(() => {
    const edge = (nav.offsetParent ?? document.documentElement).getBoundingClientRect().right;
    nav.style.right = `${Math.max(0, edge - controls.getBoundingClientRect().left + 12)}px`;
  });
  fit.observe(controls);
  fit.observe(controls.parentElement!);
});
onBeforeUnmount(() => fit?.disconnect());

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
/* Until the script measures the controls, the right edge clears the usual mode badge, assistant button and account menu. */
.console-header-crumbs { position: absolute; left: 264px; right: 280px; display: flex; align-items: center; gap: 12px; min-width: 0; overflow-x: clip; font-size: 12px; color: #85909C; white-space: nowrap; }
.console-header-crumbs .current { color: #E9EEF4; overflow: hidden; text-overflow: ellipsis; }
.console-header-crumbs a:hover { color: #6BA6FF; }
/* Only the links take clicks: the box's empty right part can lie over the header controls. */
.console-header-crumbs { pointer-events: none; }
.console-header-crumbs a { pointer-events: auto; }
html:has(.sidebar-collapsed) .console-header-crumbs { left: 96px; }
.console-skip-link { position: fixed; left: 16px; top: -100px; z-index: 100; padding: 10px 16px; border-radius: 4px; background: #6BA6FF; color: #0B1015; }
.console-skip-link:focus { top: 8px; }
@media (max-width: 639px) {
  .console-header-crumbs, html:has(.sidebar-collapsed) .console-header-crumbs { left: 56px; right: 232px; gap: 8px; }
  .console-header-crumbs .home { display: none; }
  /* The assistant's opener keeps its icon and, for a screen reader, its name. */
  #af-header-nav button.afcl-button[aria-expanded]:has(> svg) { font-size: 0; gap: 0; padding-inline: 9px; }
}
</style>
