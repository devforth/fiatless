<template>
  <LiveUpdates :topics="BADGE_TOPICS" @change="badgesChanged" />
  <DepositToasts v-if="mayReadBalances" />
  <a class="console-skip-link" href="#console-content" @click.prevent="focusContent">Skip to page content</a>
  <div class="console-top-title">
    <nav v-if="heading.parent" class="console-crumb" aria-label="Breadcrumb">
      <RouterLink :to="heading.parent.to">{{ heading.parent.label }}</RouterLink>
      <svg
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        stroke-width="2"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
      >
        <path d="M9.5 6l6 6-6 6" />
      </svg>
    </nav>
    <!-- A page that names itself teleports its h1 here (PageHeader, RecordHeading); until then the route's name is it. -->
    <div :id="TOP_TITLE_ID" class="console-top-heading">
      <h1 v-if="!claimed">{{ heading.title }}</h1>
    </div>
  </div>
  <div :id="TOP_ACTIONS_ID" class="console-top-actions"></div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, unref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import adminforth from "@/adminforth";
import { i18nInstance } from "@/i18n";
import LiveUpdates from "./LiveUpdates.vue";
import { BADGE_TOPICS } from "../shared/liveTopics";
import DepositToasts from "./DepositToasts.vue";
import { can } from "../shared/can";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import {
  TOP_ACTIONS_ID,
  TOP_TITLE_ID,
  badgeRefreshDelay,
  currentEntry,
  onTopBar,
  routeHeading,
  setTopBarReady,
  titleClaimed,
  vendorButtonNames,
} from "../lib/topBar";

const route = useRoute();
const router = useRouter();
const core = useCoreStore();

const listTitle = (resourceId: string) => {
  const list = router.resolve({ path: `/resource/${resourceId}` });
  const custom =
    typeof list.name === "string" && list.name.startsWith("/resource/") ? String(list.meta.title ?? "") : "";
  return custom || core.resourceById[resourceId]?.label || resourceId;
};
const heading = computed(() => routeHeading(route, listTitle));
// Deposit toasts only for a viewer who may read balances; no key means no read.
const mayReadBalances = computed(() => can(core.adminUser, "custom:balances.read"));

// The vendor's account and phone menu buttons are named through its i18n messages, which re-render when merged.
const i18n = i18nInstance?.global;
function nameVendorButtons(role: unknown) {
  const locale = unref(i18n?.locale);
  if (i18n && typeof locale === "string") i18n.mergeLocaleMessage(locale, vendorButtonNames(role));
}
watch(
  () => [core.adminUser?.dbUser?.role, unref(i18n?.locale)],
  ([role]) => nameVendorButtons(role),
  { immediate: true },
);

const claimed = ref(titleClaimed());
const offTopBar = onTopBar(() => {
  claimed.value = titleClaimed();
});

// AdminForth marks no menu entry on a record page and none with aria-current: mark the one this route belongs to.
function markCurrent() {
  const target = currentEntry(route.path);
  for (const link of document.querySelectorAll<HTMLAnchorElement>("#logo-lightSidebar a.af-menu-link")) {
    const path = new URL(link.href, location.href).pathname.slice(CONSOLE_BASE_URL.length) || "/";
    if (target && path === target.path) link.setAttribute("aria-current", target.current);
    else link.removeAttribute("aria-current");
  }
}
// The menu renders after its fetch and re-renders on a refresh: watch the shell for it, then the menu itself.
let menuWatch: MutationObserver | undefined;
let shellWatch: MutationObserver | undefined;
let watched: HTMLElement | null = null;
function watchMenu() {
  const sidebar = document.getElementById("logo-lightSidebar");
  if (sidebar && sidebar !== watched) {
    menuWatch?.disconnect();
    menuWatch = new MutationObserver(markCurrent);
    menuWatch.observe(sidebar, { childList: true, subtree: true });
    watched = sidebar;
  }
  markCurrent();
}
watch(
  () => route.path,
  () => nextTick(markCurrent),
);

// Badges move with what they count (BADGE_TOPICS), at most once per 30 s; a person's own case decision refreshes at once.
let lastRefresh = 0;
let pending: ReturnType<typeof setTimeout> | null = null;
function badgesChanged() {
  if (pending) return;
  pending = setTimeout(
    () => {
      pending = null;
      lastRefresh = Date.now();
      void adminforth.menu.refreshMenuBadges();
    },
    badgeRefreshDelay(lastRefresh, Date.now()),
  );
}

onMounted(() => {
  setTopBarReady(true);
  const shell = document.getElementById("app")?.firstElementChild;
  if (shell) {
    shellWatch = new MutationObserver(watchMenu);
    shellWatch.observe(shell, { childList: true });
  }
  watchMenu();
});
onBeforeUnmount(() => {
  nameVendorButtons(undefined);
  setTopBarReady(false);
  offTopBar();
  menuWatch?.disconnect();
  shellWatch?.disconnect();
  if (pending) clearTimeout(pending);
});

function focusContent() {
  const content = document.querySelector<HTMLElement>(".af-content-wrapper");
  if (content) {
    content.id = "console-content";
    content.tabIndex = -1;
    content.focus();
  }
}
</script>
