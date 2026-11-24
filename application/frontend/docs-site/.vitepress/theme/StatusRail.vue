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
// A rail whose columns (in 12px mono characters; names are 14px) cannot share the block's 654px unbroken is listed a state per row.
const columnCh = (s) => Math.max(s.name.length * 7 / 6 + (s.kind === 'final' ? 7 : 0), ...s.events.map((e) => e.length), 7)
const wide = computed(() => {
  const cols = steps.value.map(columnCh)
  if (finals.value.length) cols.push(Math.max(...finals.value.map(columnCh)))
  return cols.reduce((a, b) => a + b, 0) + (cols.length - 1) * 3 > 90
})
</script>

<template>
  <figure class="fl-rail" :class="{ 'fl-rail--wide': wide }" :style="{ '--fl-rail-rows': Math.max(finals.length, 1) }">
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
/* A raised block with the code blocks' edge, so a rail reads apart from the prose. A state per row by default;
   a rail that fits its block runs as one row (the container query below). */
.fl-rail {
  container: fl-rail / inline-size;
  margin: 24px 0;
  padding: 16px;
  border: 1px solid var(--vp-c-border);
  border-radius: var(--fl-radius-block);
  background: var(--vp-c-bg-alt);
  /* Inline code keeps its chip on the raised block, as in the warning blocks. */
  --vp-code-bg: var(--vp-c-bg);
}

.vp-doc .fl-rail > .fl-label {
  margin-top: 0;
}

.vp-doc .fl-rail ol {
  margin: 12px 0 0;
  padding: 0;
  list-style: none;
}

.vp-doc .fl-rail li {
  display: grid;
  grid-template-areas: 'glyph name final' 'glyph events events';
  grid-template-columns: 1rem auto 1fr;
  align-items: start;
  gap: 2px 12px;
  margin: 0;
  padding: 10px 8px 10px 10px;
  font-size: 0.875rem;
  line-height: 1.375rem;
}

.vp-doc .fl-rail li + li {
  border-top: 1px solid var(--vp-c-divider);
}

.vp-doc .fl-rail ol:has(+ .fl-rail-note) {
  border-bottom: 1px solid var(--vp-c-divider);
}

.fl-rail-head {
  display: contents;
}

.fl-rail-glyph {
  grid-area: glyph;
  margin-right: 4px;
  color: var(--vp-c-danger-1);
}

.fl-rail li.step .fl-rail-glyph {
  color: var(--vp-c-text-3);
}

.fl-rail li.settled .fl-rail-glyph {
  color: var(--vp-c-success-1);
}

.fl-rail-note .fl-rail-glyph {
  color: var(--vp-c-warning-1);
}

.fl-rail-name {
  grid-area: name;
  color: var(--vp-c-text-1);
  font-family: var(--vp-font-family-mono);
}

.fl-rail-final {
  grid-area: final;
  align-self: center;
  color: var(--vp-c-text-2);
  font-size: 0.75rem;
  line-height: 1rem;
}

.fl-rail-events {
  grid-area: events;
  display: flex;
  flex-wrap: wrap;
  gap: 2px 20px;
  color: var(--vp-c-text-3);
  font-family: var(--vp-font-family-mono);
  font-size: 0.75rem;
  line-height: 1.375rem;
}

/* A name that has to wrap breaks at its dot and hangs, so each event still reads as one. */
.fl-rail-events > span {
  padding-left: 1ch;
  text-indent: -1ch;
}

/* A border, not a shadow, so forced colours keep it. */
.vp-doc .fl-rail li.current {
  border-left: 2px solid var(--vp-c-brand-1);
  padding-left: 8px;
  background: var(--vp-c-brand-soft);
}

.vp-doc .fl-rail-note {
  margin: 8px 0 0;
  color: var(--vp-c-text-2);
  font-size: 0.875rem;
  line-height: 1.5rem;
}

.vp-doc .fl-rail ol + .fl-rail-note {
  margin-top: 16px;
}

.fl-rail-note.current {
  border-left: 2px solid var(--vp-c-brand-1);
  padding-left: 8px;
  background: var(--vp-c-brand-soft);
}

/* With room, the events sit beside the state, unbroken. */
@container fl-rail (min-width: 30rem) {
  .vp-doc .fl-rail li {
    grid-template-areas: 'glyph name events' 'glyph final events';
    grid-template-columns: 1rem 6.25rem 1fr;
    grid-template-rows: auto 1fr;
    row-gap: 0;
  }

  .fl-rail-final {
    align-self: start;
  }

  .fl-rail-events > span {
    white-space: nowrap;
  }
}

@media (max-width: 639px) {
  .fl-rail {
    padding: 12px;
  }
}

/* One row: steps left to right, the finals stacked in the last column. */
@container fl-rail (min-width: 40.5rem) {
  .vp-doc .fl-rail:not(.fl-rail--wide) ol {
    display: grid;
    grid-auto-flow: column;
    grid-template-rows: repeat(var(--fl-rail-rows), auto);
    justify-content: start;
    gap: 16px 20px;
    margin: 16px 0 4px;
  }

  .vp-doc .fl-rail:not(.fl-rail--wide) li {
    position: relative;
    z-index: 0;
    display: block;
    padding: 0;
    border: 0;
    background: none;
  }

  .vp-doc .fl-rail:not(.fl-rail--wide) ol {
    border-bottom: 0;
  }

  .fl-rail:not(.fl-rail--wide) li.step {
    grid-row: 1 / -1;
  }

  /* Every head leaves the same room below the name, so events line up and the strike covers none. */
  .fl-rail:not(.fl-rail--wide) .fl-rail-head {
    position: relative;
    display: block;
    padding-bottom: 10px;
    white-space: nowrap;
  }

  .fl-rail:not(.fl-rail--wide) .fl-rail-name {
    padding-right: 8px;
    background: var(--vp-c-bg-alt);
  }

  .fl-rail:not(.fl-rail--wide) li.step .fl-rail-glyph {
    display: none;
  }

  .fl-rail:not(.fl-rail--wide) .fl-rail-events {
    display: block;
    line-height: 1.25rem;
  }

  .fl-rail:not(.fl-rail--wide) .fl-rail-events > span {
    display: block;
    padding-left: 0;
    text-indent: 0;
  }

  .fl-rail:not(.fl-rail--wide) .fl-rail-events > span + span {
    margin-top: 6px;
  }

  /* The connector runs behind each step name to the next state; the name masks it. */
  .fl-rail:not(.fl-rail--wide) li.step:not(:last-child)::after {
    content: '';
    position: absolute;
    z-index: -1;
    top: 11px;
    left: 0;
    right: -20px;
    border-top: 1px solid var(--vp-c-border);
  }

  .fl-rail:not(.fl-rail--wide) li.final::before {
    content: '';
    position: absolute;
    top: 11px;
    left: -10px;
    width: 6px;
    border-top: 1px solid var(--vp-c-border);
  }

  .fl-rail:not(.fl-rail--wide) li.final:not(:last-child)::after {
    content: '';
    position: absolute;
    top: 11px;
    left: -10px;
    height: calc(100% + 16px);
    border-left: 1px solid var(--vp-c-border);
  }

  /* The strike: the mark's middle arm under the documented state. */
  .fl-rail:not(.fl-rail--wide) li.current .fl-rail-head::after {
    content: '';
    position: absolute;
    left: 0;
    bottom: 2px;
    width: 16px;
    border-bottom: 4px solid var(--vp-c-brand-1);
  }
}
</style>
