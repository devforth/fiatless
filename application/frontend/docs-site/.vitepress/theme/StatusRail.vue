<script setup>
import { computed } from 'vue'
import { useData } from 'vitepress'
import { railFor } from '../rails.mjs'

const props = defineProps({
  family: { type: String, required: true },
  current: { type: String, default: undefined },
})

const { theme, page } = useData()
// Throws on an unknown family or state, which fails the build.
const rail = computed(() => railFor(theme.value.rails, props.family, props.current, page.value.relativePath))
const steps = computed(() => rail.value.states.filter((s) => s.kind === 'step'))
const finals = computed(() => rail.value.states.filter((s) => s.kind === 'final'))
const overlays = computed(() => rail.value.states.filter((s) => s.kind === 'overlay'))
const glyph = (s) => (s.kind === 'step' ? '○' : s.settled ? '■' : '✕')
const list = (names, type = 'conjunction') => new Intl.ListFormat('en', { type }).formatToParts(names)
</script>

<template>
  <figure class="fl-rail" :style="{ '--fl-rail-rows': Math.max(finals.length, 1) }">
    <figcaption class="fl-label">{{ rail.label }} · <code>{{ family }}</code></figcaption>
    <ol :aria-label="`${rail.label} status`">
      <li
        v-for="s in [...steps, ...finals]"
        :key="s.name"
        :class="[s.kind, { settled: s.settled, current: s.name === current }]"
        :aria-current="s.name === current ? 'step' : undefined"
      >
        <span class="fl-rail-head">
          <span class="fl-rail-name">{{ s.name }}</span>
          <span class="fl-rail-glyph" aria-hidden="true">{{ glyph(s) }}</span>
          <span v-if="s.kind === 'final'" class="fl-rail-final">final</span>
        </span>
        <span class="fl-rail-events">
          <span v-for="e in s.events" :key="e"><template v-for="(part, i) in e.split('.')" :key="i">{{ i ? '.' : '' }}<wbr v-if="i" />{{ part }}</template></span>
          <span v-if="!s.events.length">no event</span>
        </span>
      </li>
    </ol>
    <p v-for="b in rail.back" :key="b.to" class="fl-rail-note">
      Can return to <code>{{ b.to }}</code> from <template v-for="(p, i) in list(b.from)" :key="i"><code v-if="p.type === 'element'">{{ p.value }}</code><template v-else>{{ p.value }}</template></template>.
    </p>
    <p v-for="x in rail.flips" :key="x.from" class="fl-rail-note">
      <code>{{ x.from }}</code> can become <code>{{ x.to }}</code>, and <code>{{ x.from }}</code> again.
    </p>
    <p v-for="n in rail.notes" :key="n.event" class="fl-rail-note">{{ n.text }} <code>{{ n.event }}</code>.</p>
    <p
      v-for="s in overlays"
      :key="s.name"
      class="fl-rail-note"
      :class="{ current: s.name === current }"
      :aria-current="s.name === current ? 'step' : undefined"
    >
      <template v-if="s.note">{{ s.note }}: </template><span class="fl-rail-glyph" aria-hidden="true">▲</span>
      <code>{{ s.name }}</code><template v-if="s.events.length">, sent as <template v-for="(p, i) in list(s.events, 'disjunction')" :key="i"><code v-if="p.type === 'element'">{{ p.value }}</code><template v-else>{{ p.value }}</template></template></template>.
    </p>
  </figure>
</template>

<style>
.fl-rail {
  margin: 24px 0;
}

.vp-doc .fl-rail ol {
  display: grid;
  grid-auto-flow: column;
  grid-template-rows: repeat(var(--fl-rail-rows), auto);
  justify-content: start;
  gap: 8px 24px;
  margin: 12px 0;
  padding: 0;
  list-style: none;
}

.vp-doc .fl-rail li {
  position: relative;
  z-index: 0;
  margin: 0;
  font-size: 0.875rem;
  line-height: 1.375rem;
}

.fl-rail li.step {
  grid-row: 1 / -1;
}

/* Every head leaves the same room below the name, so events line up and the strike covers none. */
.fl-rail-head {
  position: relative;
  display: block;
  padding-bottom: 8px;
  white-space: nowrap;
}

.fl-rail-name {
  padding-right: 8px;
  background: var(--vp-c-bg);
  color: var(--vp-c-text-1);
  font-family: var(--vp-font-family-mono);
}

.fl-rail-glyph {
  margin-right: 4px;
  color: var(--vp-c-danger-1);
}

.fl-rail li.step .fl-rail-glyph {
  display: none;
  color: var(--vp-c-text-3);
}

.fl-rail li.settled .fl-rail-glyph {
  color: var(--vp-c-success-1);
}

.fl-rail-note .fl-rail-glyph {
  color: var(--vp-c-warning-1);
}

.fl-rail-final {
  color: var(--vp-c-text-2);
  font-size: 0.75rem;
}

.fl-rail-events {
  display: block;
  color: var(--vp-c-text-3);
  font-family: var(--vp-font-family-mono);
  font-size: 0.75rem;
  line-height: 1rem;
}

/* A name that wraps at its dot hangs, so each event reads as one. */
.fl-rail-events > span {
  display: block;
  padding-left: 1ch;
  text-indent: -1ch;
}

.fl-rail-events > span + span {
  margin-top: 4px;
}

/* The connector runs behind each step name to the next state; the name masks it. */
.fl-rail li.step:not(:last-child)::after {
  content: '';
  position: absolute;
  z-index: -1;
  top: 11px;
  left: 0;
  right: -24px;
  border-top: 1px solid var(--vp-c-border);
}

.fl-rail li.final::before {
  content: '';
  position: absolute;
  top: 11px;
  left: -12px;
  width: 8px;
  border-top: 1px solid var(--vp-c-border);
}

.fl-rail li.final:not(:last-child)::after {
  content: '';
  position: absolute;
  top: 11px;
  left: -12px;
  height: calc(100% + 8px);
  border-left: 1px solid var(--vp-c-border);
}

/* The strike: the mark's middle arm under the documented state. */
.fl-rail li.current .fl-rail-head::after {
  content: '';
  position: absolute;
  left: 0;
  bottom: 2px;
  width: 16px;
  border-bottom: 4px solid var(--vp-c-brand-1);
}

.vp-doc .fl-rail-note {
  margin: 4px 0 0;
  color: var(--vp-c-text-2);
  font-size: 0.875rem;
  line-height: 1.375rem;
}

.fl-rail-note.current {
  border-left: 2px solid var(--vp-c-brand-1);
  padding-left: 8px;
  background: var(--vp-c-brand-soft);
}

@media (max-width: 639px) {
  .vp-doc .fl-rail ol {
    display: block;
  }

  .vp-doc .fl-rail li {
    display: grid;
    grid-template-areas: 'glyph name final' 'glyph name events';
    grid-template-columns: 1rem 7.5rem 1fr;
    align-items: start;
    column-gap: 8px;
    min-height: 44px;
    padding: 6px 8px 6px 10px;
  }

  .fl-rail li.step {
    grid-template-areas: 'glyph name events';
  }

  .fl-rail-head {
    display: contents;
  }

  .fl-rail-glyph {
    grid-area: glyph;
  }

  .fl-rail-name {
    grid-area: name;
    background: none;
  }

  .fl-rail-final {
    grid-area: final;
  }

  .fl-rail-events {
    grid-area: events;
  }

  .fl-rail li.step .fl-rail-glyph {
    display: inline;
  }

  .fl-rail li::before,
  .fl-rail li::after,
  .fl-rail li.current .fl-rail-head::after {
    display: none;
  }

  /* A border, not a shadow, so forced colours keep it; the others have none to keep. */
  .vp-doc .fl-rail li.current {
    border-left: 2px solid var(--vp-c-brand-1);
    padding-left: 8px;
    background: var(--vp-c-brand-soft);
  }
}
</style>
