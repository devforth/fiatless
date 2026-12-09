import { posix } from 'node:path'
import { deref } from './gen.mjs'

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

// A relative link to a repository file outside the site opens that file on GitHub; on the site it is the file's
// download, a full page load. Any other link that leaves the site would 404 here.
export function downloadsPlugin(md, { downloads, siteDir }) {
  md.core.ruler.push('fiatless_downloads', (state) => {
    const from = posix.dirname(posix.join(siteDir, state.env?.relativePath ?? ''))
    for (const child of state.tokens.flatMap((token) => token.children ?? [])) {
      const href = child.type === 'link_open' ? child.attrGet('href') : null
      if (!href || /^([a-z][a-z0-9+.-]*:|[#/])/i.test(href)) continue
      const target = posix.normalize(posix.join(from, decodeURI(href).split('#')[0]))
      if (target === siteDir || target.startsWith(`${siteDir}/`)) continue
      if (!downloads[target]) throw new Error(`${page(state.env)}: ${href} leaves the docs site, which serves no copy of ${target}`)
      child.attrSet('href', `/${downloads[target]}`)
      child.attrSet('download', '')
    }
  })
}

// The properties an object at this schema holds, through $ref, allOf, anyOf, oneOf and array items.
function properties(doc, schema, seen = new Set()) {
  const s = deref(doc, schema)
  if (!s || typeof s !== 'object' || seen.has(s)) return []
  seen.add(s)
  const parts = [...(s.allOf ?? []), ...(s.anyOf ?? []), ...(s.oneOf ?? []), ...(s.items ? [s.items] : [])]
  return [...Object.entries(s.properties ?? {}), ...parts.flatMap((part) => properties(doc, part, seen))]
}

// `page.next_cursor` is a path: each segment is a property of the object the one before it holds.
function addPaths(doc, schema, prefix, out, ancestors = [deref(doc, schema)]) {
  for (const [key, child] of properties(doc, schema)) {
    out.add(prefix + key)
    const target = deref(doc, child)
    if (!ancestors.includes(target)) addPaths(doc, child, `${prefix}${key}.`, out, [...ancestors, target])
  }
}

// Names the two spec files define, plus facts.json keys: a state only its trigger allows is not public.
export function knownIdentifiers({ spec, catalog, facts }) {
  const names = new Set(['null', 'true', 'false', ...Object.keys(catalog.webhooks ?? {}), ...Object.keys(facts)])
  const fields = new Set()
  const values = (node) => {
    if (typeof node === 'string') names.add(node)
    else if (node && typeof node === 'object') Object.values(node).forEach(values)
  }
  for (const doc of [spec, catalog]) {
    const walk = (node) => {
      if (!node || typeof node !== 'object') return
      if (typeof node.operationId === 'string') names.add(node.operationId)
      if (typeof node.name === 'string' && typeof node.in === 'string') fields.add(node.name)
      if (node.properties && typeof node.properties === 'object') addPaths(doc, node, '', fields)
      for (const [key, value] of Object.entries(node)) {
        if (VALUE_KEYS.includes(key)) values(value)
        walk(value)
      }
    }
    walk(doc)
  }
  return { names, fields }
}

// A backticked identifier in prose must be a name the spec, the event catalog or facts.json defines.
export function identifierPlugin(md, { names, fields, skip = () => false }) {
  const known = (text) => names.has(text) || fields.has(text)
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
