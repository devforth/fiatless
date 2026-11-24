<template>
  <!-- One attention row: an amber triangle, the item (linking to it), its amber short amount, a chevron, one action. -->
  <li class="s-line">
    <component :is="href ? 'a' : 'div'" :href="href || undefined" class="s-line-item">
      <svg width="20" height="20" viewBox="0 0 24 24" fill="none" :stroke="tone === 'bad' ? '#FF8A80' : '#F2B45C'" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" class="flex-none"><path d="M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2" /></svg>
      <span class="s-line-text">
        <span class="s-what"><span class="sr-only">{{ tone === 'bad' ? 'Alert: ' : 'Warning: ' }}</span>{{ what }}</span>
        <!-- The chevron shares a group with the last item, so on a phone it never wraps alone. -->
        <span v-if="short || detail || href" class="s-line-tail">
          <span v-if="short && detail" class="s-short">{{ short }}</span>
          <span class="s-line-last">
            <span v-if="detail" class="s-muted">{{ detail }}</span>
            <span v-else-if="short" class="s-short">{{ short }}</span>
            <svg v-if="href" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="#9AA7B4" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" class="flex-none"><path d="M9.5 6l6 6-6 6" /></svg>
          </span>
        </span>
      </span>
    </component>
    <div v-if="$slots.default" class="s-line-action"><slot /></div>
  </li>
</template>

<script setup lang="ts">
withDefaults(defineProps<{ what: string; short?: string; detail?: string; href?: string; tone?: "warn" | "bad" }>(), {
  short: "", detail: "", href: "", tone: "warn",
});
</script>
