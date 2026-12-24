<template>
  <!-- One attention row: an amber triangle, the item (linking to it), its amber short amount, a chevron, one action. -->
  <li class="s-line">
    <!-- A docs page opens beside the console, never in its place. -->
    <component
      :is="href ? 'a' : 'div'"
      :href="link || undefined"
      :target="external ? '_blank' : undefined"
      :rel="external ? 'noopener noreferrer' : undefined"
      class="s-line-item"
    >
      <Icon name="warning" :size="20" class="flex-none" :style="{ color: tone === 'bad' ? '#FF8A80' : '#F2B45C' }" />
      <span class="s-line-text">
        <span class="s-what"
          ><span class="sr-only">{{ tone === "bad" ? "Alert: " : "Warning: " }}</span
          >{{ what }}<span v-if="external" class="sr-only"> (opens in a new tab)</span></span
        >
        <!-- The chevron shares a group with the last item, so on a phone it never wraps alone. -->
        <span v-if="short || detail || href" class="s-line-tail">
          <span v-if="short && detail" class="s-short">{{ short }}</span>
          <span class="s-line-last">
            <span v-if="detail" class="s-muted">{{ detail }}</span>
            <span v-else-if="short" class="s-short">{{ short }}</span>
            <Icon v-if="href" name="chevron" class="flex-none" style="color: #9aa7b4" />
          </span>
        </span>
      </span>
    </component>
    <div v-if="$slots.default" class="s-line-action"><slot /></div>
  </li>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useCoreStore } from "@/stores/core";
import Icon from "./Icon.vue";
import { docsHref } from "../shared/docsLinks";
import { runtimeDocsUrl } from "../shared/runbooks";

const props = withDefaults(
  defineProps<{ what: string; short?: string; detail?: string; href?: string; tone?: "warn" | "bad" }>(),
  {
    short: "",
    detail: "",
    href: "",
    tone: "warn",
  },
);
const external = computed(() => /^https?:\/\//.test(props.href));
// A docs page opens on the docs base the console runs with.
const core = useCoreStore();
const link = computed(() => docsHref(props.href, runtimeDocsUrl(core.config)) ?? props.href);
</script>
