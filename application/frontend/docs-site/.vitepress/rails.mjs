// Kept by hand: each family's page and wording. Its events come from the catalog.
export const FAMILIES = {
  wallet: {
    title: 'Wallet events',
    label: 'Customer address',
    statuses: 'WalletStatus',
    facts: 'wallet',
    settled: 'active',
    // History-sync events carry the history's status, not the wallet's.
    skip: 'wallet.history_sync.',
  },
  transaction: {
    title: 'Payment events',
    label: 'Payment',
    statuses: 'TransactionStatus',
    // No trigger limits a transaction's states, so this return is kept by hand.
    flips: [['confirmed', 'reverted']],
  },
  withdrawal: {
    title: 'Payout events',
    label: 'Payout',
    statuses: 'WithdrawalStatus',
    facts: 'withdrawal',
    settled: 'confirmed',
    notes: [['Retries ran out: sent as', 'withdrawal.attempts_exhausted']],
    overlays: { reconciliation_required: 'After a reorg' },
  },
}

// An event's JSON body in the catalog: its schema, its first example, and every example.
export function eventBody(catalog, type) {
  const resolve = (node) => (node?.$ref ? resolve(node.$ref.slice(2).split('/').reduce((n, key) => n?.[key], catalog)) : node)
  const media = resolve(catalog.webhooks?.[type]?.post?.requestBody)?.content?.['application/json']
  const examples = media?.example !== undefined ? [media.example] : Object.values(media?.examples ?? {}).map((e) => resolve(e)?.value)
  return { schema: media?.schema, example: examples[0], examples }
}

const isPair = (p) => Array.isArray(p) && p.length === 2 && p.every((s) => typeof s === 'string')

function factList(facts, key, valid) {
  const value = facts[key]
  if (!Array.isArray(value) || !value.every(valid)) throw new Error(`facts.json: ${key} is missing or malformed`)
  return value
}

// States come from the spec enum, finals and back-edges from facts.json, events from each example's data.status.
export function buildRails({ spec, catalog, facts }) {
  const known = new Set(Object.keys(catalog.webhooks ?? {}))
  const rails = {}
  for (const [family, f] of Object.entries(FAMILIES)) {
    const enumeration = spec.components?.schemas?.[f.statuses]?.enum
    if (!Array.isArray(enumeration)) throw new Error(`${family} rail: fiatless-v1.yaml has no ${f.statuses} enum`)
    const event = (name) => {
      if (!known.has(name)) throw new Error(`${family} rail: unknown event ${name}, not in the event catalog`)
      return name
    }
    const state = (name) => {
      if (!enumeration.includes(name)) throw new Error(`${family} rail: unknown state ${name}, not in ${f.statuses}`)
      return name
    }
    const events = {}
    for (const type of known) {
      if (!type.startsWith(`${family}.`) || (f.skip && type.startsWith(f.skip))) continue
      const { examples } = eventBody(catalog, type)
      if (!examples.length || examples.includes(undefined)) throw new Error(`${family} rail: event ${type} has no example in the catalog`)
      // One event can announce several statuses, one per example.
      for (const status of new Set(examples.map((example) => example.data?.status))) {
        if (status !== undefined) (events[state(status)] ??= []).push(type)
      }
    }
    Object.keys(f.overlays ?? {}).forEach(state)
    const notes = (f.notes ?? []).map(([text, name]) => ({ text, event: event(name) }))
    const flips = (f.flips ?? []).map(([from, to]) => ({ from: state(from), to: state(to) }))

    // Facts may name states the public enum hides; the rail draws public ones only.
    const edges = f.facts
      ? factList(facts, `${f.facts}_transitions`, isPair).filter((pair) => pair.every((s) => enumeration.includes(s)))
      : []
    if (f.facts && !edges.length) throw new Error(`${family} rail: facts.json has no transitions between ${f.statuses} values`)
    const finals = f.facts ? factList(facts, `${f.facts}_final`, (s) => typeof s === 'string') : []
    const moving = new Set(edges.flat())
    const kind = (s) => (finals.includes(s) ? 'final' : !f.facts || moving.has(s) ? 'step' : 'overlay')

    if (f.settled && kind(state(f.settled)) !== 'final') throw new Error(`${family} rail: ${f.settled} is not final in facts.json`)
    for (const name of Object.keys(f.overlays ?? {})) {
      if (kind(name) !== 'overlay') throw new Error(`${family} rail: ${name} moves in facts.json, so it is not an overlay`)
    }

    const states = enumeration.map((name) => ({
      name,
      kind: kind(name),
      settled: name === f.settled,
      events: events[name] ?? [],
      note: f.overlays?.[name],
    }))
    const steps = states.filter((s) => s.kind === 'step').map((s) => s.name)
    const back = new Map()
    for (const [from, to] of edges) {
      if (steps.includes(from) && steps.includes(to) && steps.indexOf(to) < steps.indexOf(from)) {
        back.set(to, [...(back.get(to) ?? []), from].sort((a, b) => steps.indexOf(a) - steps.indexOf(b)))
      }
    }
    rails[family] = { label: f.label, states, back: [...back].map(([to, from]) => ({ to, from })), notes, flips }
  }
  return rails
}

export function railFor(rails, family, current, page = 'a page') {
  const rail = rails?.[family]
  if (!rail) throw new Error(`${page}: StatusRail has unknown family "${family}", expected ${Object.keys(rails ?? {}).join(', ')}`)
  if (current !== undefined && !rail.states.some((s) => s.name === current)) {
    throw new Error(`${page}: StatusRail has unknown state "${current}" for family "${family}"`)
  }
  return rail
}
