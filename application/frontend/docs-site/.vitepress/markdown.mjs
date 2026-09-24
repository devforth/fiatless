const MUSTACHE = /\{\{([^}]*)\}\}/g
const IDENTIFIER = /^[a-z][A-Za-z0-9_]*([.:][a-z_][A-Za-z0-9_]*)*$/
const VALUE_KEYS = ['enum', 'const', 'default', 'example', 'examples', 'x-required-scopes']

const page = (env) => env?.relativePath ?? 'markdown'

// `{{ facts.key }}` becomes the value from facts.json before the page is parsed.
export function factsPlugin(md, facts) {
  md.core.ruler.after('normalize', 'fiatless_facts', (state) => {
    state.src = state.src.replace(MUSTACHE, (all, expression) => {
      if (!/\bfacts\b/.test(expression)) return all
      const key = /^\s*facts\.(\w+)\s*$/.exec(expression)?.[1]
      const value = key && Object.hasOwn(facts, key) ? facts[key] : undefined
      if (typeof value !== 'number' && typeof value !== 'string') {
        throw new Error(`${page(state.env)}: {{${expression}}} names no number or string in facts.json`)
      }
      return String(value)
    })
  })
}

// Every name the two spec files and facts.json define: keys, operationIds, event types and values.
export function knownIdentifiers({ spec, catalog, facts }) {
  const names = new Set(['null', 'true', 'false', ...Object.keys(catalog.webhooks ?? {}), ...Object.keys(facts)])
  const fields = new Set()
  const values = (node) => {
    if (typeof node === 'string') names.add(node)
    else if (node && typeof node === 'object') Object.values(node).forEach(values)
  }
  const walk = (node) => {
    if (!node || typeof node !== 'object') return
    if (typeof node.operationId === 'string') names.add(node.operationId)
    if (typeof node.name === 'string' && typeof node.in === 'string') fields.add(node.name)
    for (const [key, value] of Object.entries(node)) {
      if (key === 'properties' && value && typeof value === 'object') Object.keys(value).forEach((k) => fields.add(k))
      if (VALUE_KEYS.includes(key)) values(value)
      walk(value)
    }
  }
  walk(spec)
  walk(catalog)
  values(facts)
  return { names, fields }
}

// A backticked identifier in prose must be a name the spec, the event catalog or facts.json defines.
export function identifierPlugin(md, { names, fields, skip = () => false }) {
  const known = (text) =>
    names.has(text) || fields.has(text) || (!text.includes(':') && text.split('.').every((part) => fields.has(part)))
  md.core.ruler.after('inline', 'fiatless_identifiers', (state) => {
    if (skip(state.env?.relativePath ?? '')) return
    const unknown = new Set()
    for (const token of state.tokens) {
      for (const child of token.children ?? []) {
        if (child.type === 'code_inline' && IDENTIFIER.test(child.content) && !known(child.content)) unknown.add(child.content)
      }
    }
    if (unknown.size) {
      const list = [...unknown].map((name) => `\`${name}\``).join(', ')
      throw new Error(`${page(state.env)}: ${list} is not an operationId, field, event type, error code or enum value`)
    }
  })
}
