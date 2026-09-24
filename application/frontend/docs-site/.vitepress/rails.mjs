// Kept by hand: the page and wording for each family, and the event each state sends.
export const FAMILIES = {
  wallet: {
    title: 'Wallet events',
    label: 'Customer address',
    statuses: 'WalletStatus',
    facts: 'wallet',
    settled: 'active',
    events: {
      queued: ['wallet.allocation.requested', 'wallet.allocation.retry_scheduled'],
      allocating: ['wallet.allocation.started'],
      active: ['wallet.activated'],
      failed: ['wallet.allocation.failed'],
    },
  },
  transaction: {
    title: 'Payment events',
    label: 'Payment',
    statuses: 'TransactionStatus',
    events: {
      confirmed: ['transaction.confirmed'],
      reverted: ['transaction.reverted'],
    },
  },
  withdrawal: {
    title: 'Payout events',
    label: 'Payout',
    statuses: 'WithdrawalStatus',
    facts: 'withdrawal',
    settled: 'confirmed',
    events: {
      queued: ['withdrawal.queued'],
      signing: ['withdrawal.signing'],
      broadcast: ['withdrawal.broadcast'],
      confirming: ['withdrawal.confirming'],
      confirmed: ['withdrawal.confirmed'],
      failed: ['withdrawal.failed'],
      reconciliation_required: ['withdrawal.reorg_detected'],
    },
    notes: [['Retries ran out: sent as', 'withdrawal.attempts_exhausted']],
    overlays: { reconciliation_required: 'After a reorg' },
  },
}

const isPair = (p) => Array.isArray(p) && p.length === 2 && p.every((s) => typeof s === 'string')

function factList(facts, key, valid) {
  const value = facts[key]
  if (!Array.isArray(value) || !value.every(valid)) throw new Error(`facts.json: ${key} is missing or malformed`)
  return value
}

// States and their order come from the spec enum, finals and back-edges from facts.json, events from the catalog.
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
    for (const [name, events] of Object.entries(f.events)) {
      state(name)
      events.forEach(event)
    }
    Object.keys(f.overlays ?? {}).forEach(state)
    const notes = (f.notes ?? []).map(([text, name]) => ({ text, event: event(name) }))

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
      events: f.events[name] ?? [],
      note: f.overlays?.[name],
    }))
    const steps = states.filter((s) => s.kind === 'step').map((s) => s.name)
    const back = new Map()
    for (const [from, to] of edges) {
      if (steps.includes(from) && steps.includes(to) && steps.indexOf(to) < steps.indexOf(from)) {
        back.set(to, [...(back.get(to) ?? []), from].sort((a, b) => steps.indexOf(a) - steps.indexOf(b)))
      }
    }
    rails[family] = { label: f.label, states, back: [...back].map(([to, from]) => ({ to, from })), notes }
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
