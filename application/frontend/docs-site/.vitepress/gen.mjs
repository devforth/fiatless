import { copyFileSync, existsSync, mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { STATUS_CODES } from 'node:http'
import { basename, dirname, join, posix } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { parse, stringify } from 'yaml'
import { FAMILIES, eventBody } from './rails.mjs'
import { tokensCss } from './tokens.mjs'


// VitePress lowercases every link fragment, so a heading id with capitals is never reached: ids are the lowercase operationId.
export const anchorOf = (operationId) => operationId.toLowerCase()

export const siteRoot = fileURLToPath(new URL('..', import.meta.url))
const repoRoot = join(siteRoot, '../../..')
const METHODS = ['get', 'put', 'post', 'patch', 'delete']

// Written by generate(), never by hand; the prose identifier rule skips them.
const OPERATOR_REFERENCE = ['http', 'cli', 'alerts', 'settings'].map((name) => `operate/reference/${name}.md`)
const GENERATED = ['api/', 'webhooks/events/', '.generated/', 'openapi.yaml', ...OPERATOR_REFERENCE]
export const isGenerated = (path) => GENERATED.some((dir) => path.startsWith(dir))

// Operator pages answer to the Go docs checks, which read them against the code, not to the merchant contract.
export const isOperatorPage = (path) => path.startsWith('operate/')

// Each input's place in the repo; a fixture folder holds them side by side under their file names.
export const INPUTS = {
  spec: 'application/backend/api/fiatless-v1.yaml',
  catalog: 'application/backend/api/fiatless-v1-webhooks.yaml',
  facts: 'application/backend/api/facts.json',
  operatorSpec: 'application/backend/api/fiatless-operator.yaml',
  operator: 'application/backend/api/operator.json',
  alertRules: 'application/deploy/alert-rules.yml',
  envReference: 'application/deploy/production/production.env.reference',
}

// Served as they are under /operate/downloads/; buildEnd copies them. A page links the repository file itself, which
// GitHub opens, and the site serves that link as the download (markdown.mjs).
export const SITE_DIR = 'application/frontend/docs-site'
export const DOWNLOADS = {
  'alert-rules.yml': INPUTS.alertRules,
  'production.env.reference': INPUTS.envReference,
  'compose.yml': 'application/deploy/production/compose.yml',
  'bootstrap-db-roles.sh': 'application/deploy/bootstrap-db-roles.sh',
  'fiatless-cli': 'application/deploy/fiatless-cli',
}
export const downloadOf = Object.fromEntries(Object.entries(DOWNLOADS).map(([name, path]) => [path, `operate/downloads/${name}`]))

// A link from a site page to a repository file, relative, so it resolves on GitHub too.
export const repoLink = (page, path) => posix.relative(posix.dirname(posix.join(SITE_DIR, page)), path)

// A missing file fails the build: the site is made from the code's contracts or not at all.
export function loadInputs(dir) {
  const inputs = {}
  for (const [name, path] of Object.entries(INPUTS)) {
    const text = readFileSync(dir ? join(dir, basename(path)) : join(repoRoot, path), 'utf8')
    inputs[name] = path.endsWith('.json') ? JSON.parse(text) : /\.ya?ml$/.test(path) ? parse(text) : text
  }
  return inputs
}

// operator.json's numbers join facts.json's; a name in both would have two answers.
export function allFacts({ facts, operator }) {
  const both = Object.keys(operator.facts).filter((key) => Object.hasOwn(facts, key))
  if (both.length) throw new Error(`facts.json and operator.json both define ${both.join(', ')}`)
  return { ...facts, ...operator.facts }
}

export function copyDownloads(outDir) {
  mkdirSync(join(outDir, 'operate/downloads'), { recursive: true })
  for (const [name, path] of Object.entries(DOWNLOADS)) copyFileSync(join(repoRoot, path), join(outDir, 'operate/downloads', name))
}

// Schemas.

function ref(doc, pointer) {
  const node = pointer.slice(2).split('/').reduce((n, key) => n?.[key], doc)
  if (node === undefined) throw new Error(`unresolved $ref ${pointer}`)
  return node
}

export const deref = (doc, node) => (node?.$ref ? deref(doc, ref(doc, node.$ref)) : node)

// Peels $ref, a one-branch allOf and a null branch; `name` is the first schema name met.
function unwrap(doc, schema) {
  let s = schema ?? {}
  let nullable = false
  let name
  for (;;) {
    const branches = s.oneOf ?? s.anyOf
    if (s.$ref) {
      name ??= s.$ref.split('/').pop()
      s = ref(doc, s.$ref)
    } else if (branches?.length === 2 && branches.some((b) => b.type === 'null')) {
      nullable = true
      s = branches.find((b) => b.type !== 'null')
    } else if (s.allOf?.length === 1 && !s.properties) {
      s = s.allOf[0]
    } else break
  }
  let type = s.type
  if (Array.isArray(type)) {
    nullable ||= type.includes('null')
    type = type.find((t) => t !== 'null')
  }
  return { s, type, nullable, name }
}

const isObject = ({ s, type }) => type === 'object' || s.properties !== undefined || s.allOf !== undefined

function objectOf(doc, schema) {
  const out = { properties: {}, required: [] }
  const add = (part) => {
    const s = deref(doc, part)
    for (const p of s.allOf ?? []) add(p)
    Object.assign(out.properties, s.properties)
    out.required.push(...(s.required ?? []))
  }
  add(schema)
  return out
}

// Markdown. Spec prose lands in a Vue template, where a bare `<` opens a tag.

const code = (value) => `\`${typeof value === 'string' ? value : JSON.stringify(value)}\``
// Inline code keeps a {{ }} as written (config.mjs); outside it, Vue would print nothing.
function prose(text) {
  const parts = String(text).split(/(`[^`]*`)/)
  const bare = parts.find((part, i) => !(i % 2) && part.includes('{{'))
  if (bare) throw new Error(`spec prose holds {{ outside backticks, which the page would drop: ${bare.trim().slice(0, 80)}`)
  return parts.map((part, i) => (i % 2 ? part : part.replaceAll('<', '&lt;'))).join('')
}
const cell = (text) => prose(text).replace(/\s+/g, ' ').replaceAll('|', '\\|').trim()
const firstParagraph = (text) => text?.trim().split(/\n\s*\n/)[0].replace(/\s+/g, ' ')
const sentence = (text) => (text && !/[.!?]$/.test(text) ? `${text}.` : text)
const fence = (lang, body) => `\`\`\`${lang}\n${body}\n\`\`\``
const label = (text) => `<p class="fl-label">${text}</p>`
const caption = (text) => `<p class="fl-caption">${text}</p>`
const frontmatter = (title) => `---\ntitle: ${JSON.stringify(title)}\n---\n`
const statusLine = (code) => `${code} ${STATUS_CODES[code] ?? ''}`.trim()
const shellName = (name) => name.toUpperCase().replace(/[^A-Z0-9]/g, '_')
const singular = (word) => word.replace(/ies$/, 'y').replace(/s$/, '')

function table(rows, head = ['Field', 'Type', 'Note']) {
  const line = (cells) => `| ${cells.map(cell).join(' | ')} |`
  return [line(head), `|${head.map(() => '---').join('|')}|`, ...rows.map(line)].join('\n')
}

function typeLabel(doc, u, ctx) {
  let text
  if (ctx.resources[u.name]) text = `[${u.name}](${ctx.resources[u.name]})`
  else if (u.type === 'array') text = `${typeLabel(doc, unwrap(doc, u.s.items), ctx)}[]`
  else if (u.s.enum) text = 'enum'
  else if (isObject(u)) text = 'object'
  else text = u.s.format ?? u.type ?? 'any'
  return u.nullable ? `${text} or null` : text
}

function note(doc, owner, u, required, request) {
  const values = u.s.enum ?? (u.type === 'array' ? unwrap(doc, u.s.items).s.enum : undefined)
  return [
    request ? (required ? 'Required.' : 'Optional.') : !required && 'Optional.',
    sentence(firstParagraph(owner.description ?? u.s.description)),
    values && `One of ${values.map(code).join(', ')}.`,
    u.s.const !== undefined && `Always ${code(u.s.const)}.`,
    u.s.default !== undefined && `Default ${code(u.s.default)}.`,
  ]
    .filter(Boolean)
    .join(' ')
}

// Nested objects expand into dotted rows; a schema another page documents becomes a link.
function fieldRows(doc, schema, ctx, request = false, prefix = '', seen = new Set()) {
  const { properties, required } = objectOf(doc, schema)
  const rows = []
  for (const [key, prop] of Object.entries(properties)) {
    const u = unwrap(doc, prop)
    const field = prefix + key
    rows.push([code(field), typeLabel(doc, u, ctx), note(doc, prop, u, required.includes(key), request)])
    const inner = u.type === 'array' ? unwrap(doc, u.s.items) : u
    if (ctx.resources[inner.name] || !isObject(inner) || seen.has(inner.s)) continue
    rows.push(...fieldRows(doc, inner.s, ctx, request, `${field}${inner === u ? '' : '[]'}.`, new Set([...seen, inner.s])))
  }
  return rows
}

// A request body with only the required fields; ids become shell variables.
function sample(doc, schema, key = '') {
  const u = unwrap(doc, schema)
  const { s } = u
  if (s.example !== undefined) return s.example
  if (s.examples?.length) return s.examples[0]
  if (s.const !== undefined) return s.const
  if (s.default !== undefined) return s.default
  if (s.enum) return s.enum[0]
  if (u.type === 'array') return [sample(doc, s.items, singular(key))]
  if (isObject(u)) {
    const { properties, required } = objectOf(doc, s)
    return Object.fromEntries(required.map((k) => [k, sample(doc, properties[k], k)]))
  }
  if (u.type === 'integer' || u.type === 'number') return s.minimum ?? 0
  if (u.type === 'boolean') return false
  return `$${shellName(key)}`
}

// REST reference.

const isAdmin = (op) => (op['x-required-scopes'] ?? []).some((scope) => scope.startsWith('admin:'))

export function apiPages(spec, keep = (op) => !isAdmin(op)) {
  const byTag = new Map((spec.tags ?? []).map((t) => [t.name, []]))
  for (const [path, item] of Object.entries(spec.paths ?? {})) {
    for (const method of METHODS) {
      const op = item[method]
      if (!op || !keep(op)) continue
      const tag = op.tags?.[0]
      if (!tag) throw new Error(`${op.operationId} has no tag, so no API page would show it`)
      if (!byTag.has(tag)) byTag.set(tag, [])
      byTag.get(tag).push({ ...op, path, method, parameters: [...(item.parameters ?? []), ...(op.parameters ?? [])] })
    }
  }
  return [...byTag]
    .filter(([, ops]) => ops.length)
    .map(([tag, ops]) => ({ tag, slug: tag.toLowerCase().replace(/\s+/g, '-'), ops }))
}

function success(doc, op) {
  for (const [status, r] of Object.entries(op.responses ?? {})) {
    const media = deref(doc, r).content?.['application/json']
    if (status.startsWith('2') && media?.schema) return { status, media }
  }
}

// Relative and to the .md file, as the hand-written pages link: the site resolves it, and so does GitHub.
const apiLink = (page, op) => `${page.slug}.md#${anchorOf(op.operationId)}`

// A schema that a GET on `/{id}` returns is documented there and linked from everywhere else.
function resources(doc, pages, link = apiLink) {
  const out = {}
  for (const page of pages) {
    for (const op of page.ops) {
      const name = op.method === 'get' && op.path.endsWith('}') && success(doc, op)?.media.schema.$ref?.split('/').pop()
      if (name) out[name] = link(page, op)
    }
  }
  return out
}

function curl(doc, op, params, ctx) {
  const query = params.filter((p) => p.in === 'query' && p.required).map((p) => `${p.name}=$${shellName(p.name)}`)
  const path = op.path.replace(/([\w-]+)\/\{\w+\}/g, (_, parent) => `${parent}/$${shellName(`${singular(parent)}_id`)}`)
  const url = `$FIATLESS_URL${ctx.base}${path}${query.length ? `?${query.join('&')}` : ''}`
  const body = deref(doc, op.requestBody)
  const schema = body?.required ? body.content?.['application/json']?.schema : undefined
  const method = op.method === 'get' || schema ? '' : ` -X ${op.method.toUpperCase()}`
  const lines = [`curl -sS${method} "${url}"`, ctx.auth ?? '  -H "Authorization: Bearer $FIATLESS_KEY"']
  if (params.some((p) => p.in === 'header' && p.name === 'Idempotency-Key')) lines.push('  -H "Idempotency-Key: $IDEMPOTENCY_KEY"')
  if (schema) lines.push('  --json @- <<JSON')
  const text = lines.join(' \\\n')
  return fence('sh', schema ? `${text}\n${JSON.stringify(sample(doc, schema), null, 2)}\nJSON` : text)
}

function operation(doc, op, ctx, level = 2) {
  const params = op.parameters.map((p) => deref(doc, p)).filter((p) => p.name !== 'X-Request-ID')
  const scopes = op['x-required-scopes'] ?? []
  const out = [
    `${'#'.repeat(level)} ${(op.summary ?? op.operationId).replace(/\.$/, '')} {#${anchorOf(op.operationId)}}`,
    '',
    [
      code(op.operationId),
      code(`${op.method.toUpperCase()} ${ctx.base}${op.path}`),
      scopes.length ? `scope ${scopes.map(code).join(', ')}` : 'any key',
      ...(op['x-testnet-only'] ? ['testnet only'] : []),
    ].join(' · '),
    '',
  ]
  if (op.description) out.push(prose(op.description.trim()), '')
  for (const [where, title] of [['header', 'Headers'], ['path', 'Path'], ['query', 'Query']]) {
    const rows = params
      .filter((p) => p.in === where)
      .map((p) => {
        const u = unwrap(doc, p.schema)
        return [code(p.name), typeLabel(doc, u, ctx), note(doc, p, u, p.required === true, true)]
      })
    if (rows.length) out.push(label(title), '', table(rows, ['Name', 'Type', 'Note']), '')
  }
  const body = deref(doc, op.requestBody)?.content?.['application/json']?.schema
  if (body) out.push(label('Body'), '', table(fieldRows(doc, body, ctx, true)), '')
  out.push(curl(doc, op, params, ctx), '')
  const responses = Object.entries(op.responses ?? {}).map(([status, r]) => {
    const res = deref(doc, r)
    const headers = Object.keys(res.headers ?? {}).filter((h) => h !== 'X-Request-ID')
    return [code(status), [sentence(firstParagraph(res.description)), headers.length && `Headers: ${headers.map(code).join(', ')}.`].filter(Boolean).join(' ')]
  })
  out.push(label('Responses'), '', table(responses, ['Status', 'Meaning']), '')
  const ok = success(doc, op)
  if (ok) {
    out.push(label(statusLine(ok.status)), '', table(fieldRows(doc, ok.media.schema, ctx)), '')
    const example = ok.media.example ?? Object.values(ok.media.examples ?? {})[0]?.value
    if (example !== undefined) out.push(caption(`Example · ${statusLine(ok.status)}`), '', fence('json', JSON.stringify(example, null, 2)), '')
  }
  return out.join('\n')
}

function indexPage(pages, ctx) {
  const rows = pages.flatMap((page) =>
    page.ops.map((op) => [
      `[${code(op.operationId)}](${apiLink(page, op)})`,
      code(`${op.method.toUpperCase()} ${ctx.base}${op.path}`),
      (op['x-required-scopes'] ?? []).map(code).join(', ') || 'any key',
    ]),
  )
  return [
    frontmatter('API reference'),
    '# Overview',
    '',
    'Every operation, with the scope its key needs. The whole contract, events included, is in [openapi.yaml](../openapi.yaml).',
    '',
    table(rows, ['Operation', 'Request', 'Scope']),
    '',
  ].join('\n')
}

function errorsTable(spec) {
  const codes = spec.components?.schemas?.ErrorCode
  if (!codes?.enum) throw new Error('fiatless-v1.yaml has no ErrorCode enum')
  const text = codes['x-enum-descriptions'] ?? {}
  const meaning = (c, i) => (Array.isArray(text) ? text[i] : text[c])
  const missing = codes.enum.filter((c, i) => typeof meaning(c, i) !== 'string' || !meaning(c, i).trim())
  if (missing.length) throw new Error(`ErrorCode has no x-enum-descriptions for ${missing.join(', ')}`)
  return `${table(codes.enum.map((c, i) => [code(c), meaning(c, i)]), ['Code', 'Meaning'])}\n`
}

// Operator reference.

// Kept by hand: the Respond page that says what to do about each rule group's alerts.
export const ALERT_PAGES = {
  'fiatless-scrape': { slug: 'readiness', title: 'Readiness' },
  'fiatless-scanner': { slug: 'scanners', title: 'Scanners' },
  'fiatless-lanes': { slug: 'lanes', title: 'Lanes' },
  'fiatless-history': { slug: 'history', title: 'History' },
  'fiatless-recovery': { slug: 'recovery', title: 'Recovery' },
  'fiatless-outbound': { slug: 'payouts', title: 'Payouts' },
  'fiatless-consolidation': { slug: 'sweeps', title: 'Sweeps' },
  'fiatless-deposit-reconciliation': { slug: 'deposits', title: 'Deposits' },
  'fiatless-kept-totals': { slug: 'ledger', title: 'Ledger totals' },
  'fiatless-webhooks': { slug: 'webhooks', title: 'Webhooks' },
}

// Every operator call on one page, a section per tag.
function httpPage(spec) {
  const pages = apiPages(spec, () => true)
  // An admin key expanded by the shell would show on curl's command line, which every account on the host reads.
  const auth = "  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'"
  const ctx = { base: spec.servers?.[0]?.url ?? '', resources: resources(spec, pages, (_, op) => `#${anchorOf(op.operationId)}`), auth }
  const rows = pages.flatMap((page) =>
    page.ops.map((op) => [
      `[${code(op.operationId)}](#${anchorOf(op.operationId)})`,
      code(`${op.method.toUpperCase()} ${ctx.base}${op.path}`),
      (op['x-required-scopes'] ?? []).map(code).join(', ') || 'any key',
    ]),
  )
  const examples =
    'Each example reads two exported variables: `FIATLESS_URL`, the api\'s origin, and `FIATLESS_KEY`, a key holding ' +
    "the call's scope. curl 8.3 or later reads the key by name, so it never shows on a command line."
  const out = [frontmatter('HTTP API'), '# HTTP API', '', prose(sentence(spec.info?.summary ?? '')), '', examples, '', table(rows, ['Operation', 'Request', 'Scope']), '']
  for (const page of pages) {
    const about = (spec.tags ?? []).find((t) => t.name === page.tag)?.description
    out.push(`## ${page.tag}`, '', ...(about ? [prose(sentence(about.trim())), ''] : []), ...page.ops.map((op) => operation(spec, op, ctx, 3)))
  }
  return out.join('\n')
}

// A group's first sentence titles it; a group without commands is a note on the whole CLI.
function cliPage(cli) {
  const out = [frontmatter('CLI'), '# CLI', '', code(cli.synopsis), '']
  for (const note of cli.groups.filter((g) => !g.commands.length)) out.push(prose(note.text), '')
  for (const group of cli.groups.filter((g) => g.commands.length)) {
    const [title, ...rest] = group.text.split(/(?<=[.:])\s+/)
    out.push(`## ${prose(title.replace(/[.:]$/, ''))}`, '', ...(rest.length ? [prose(rest.join(' ')), ''] : []))
    for (const command of group.commands) {
      out.push(`### ${command.name} {#${anchorOf(command.name)}}`, '', prose(command.description), '')
      if (command.flags.length) out.push(table(command.flags.map((f) => [code(f.flag), f.meaning]), ['Flag', 'Meaning']), '')
    }
  }
  return out.join('\n')
}

// Prometheus fills {{ $labels.x }} when it fires; on the page it is the label's name.
function alertSummary(rule) {
  const text = (rule.annotations?.summary ?? '').replace(/\{\{\s*\$(?:labels\.)?(\w+)\s*\}\}/g, (_, name) => code(`<${name}>`))
  if (text.includes('{{')) throw new Error(`alert ${rule.alert}: its summary holds a template the page cannot show`)
  return text
}

function alertsPage(rules) {
  const out = [
    frontmatter('Alerts'),
    '# Alerts',
    '',
    `Every rule in [alert-rules.yml](${repoLink('operate/reference/alerts.md', INPUTS.alertRules)}), linked to the section that says what to do.`,
    '',
  ]
  for (const group of rules.groups ?? []) {
    const page = ALERT_PAGES[group.name]
    if (!page) throw new Error(`alert group ${group.name} has no page in ALERT_PAGES`)
    const rows = group.rules
      .filter((rule) => rule.alert)
      .map((rule) => [
        `[${rule.alert}](../alerts/${page.slug}.md#${anchorOf(rule.alert)})`,
        code(rule.labels?.severity ?? ''),
        rule.for ? code(rule.for) : '',
        alertSummary(rule),
      ])
    out.push(`## ${page.title}`, '', table(rows, ['Alert', 'Severity', 'For', 'Summary']), '')
  }
  return out.join('\n')
}

// The template's lettered sections and what each assigns; a bare value ends at " #", as compose reads it.
function envSections(text) {
  const sections = []
  const lines = text.split('\n')
  lines.forEach((line, i) => {
    const head = /^# [A-Z]\. (.+?)(?: — .*)?$/.exec(line)
    if (head && /^# -{10,}$/.test(lines[i - 1] ?? '')) sections.push({ title: head[1], assignments: [] })
    const set = /^([A-Z][A-Z0-9_]*)=(.*)$/.exec(line)
    if (set && sections.length) sections.at(-1).assignments.push({ name: set[1], value: /^['"]/.test(set[2]) ? set[2] : set[2].replace(/\s+#.*$/, '') })
  })
  if (!sections.length) throw new Error('production.env.reference has no lettered sections')
  return sections
}

function settingsPage({ operator, envReference }) {
  const defaults = new Map(operator.settings.map((s) => [s.name, s.default]))
  const anchored = new Set()
  // A raw anchor, since cell() escapes markup; a name in two sections anchors at its first.
  const name = (setting) => {
    const id = anchorOf(setting)
    const anchor = anchored.has(id) ? '' : `<span id="${id}"></span>`
    anchored.add(id)
    return `${anchor}${cell(code(setting))}`
  }
  const value = (text) => (text ? cell(code(text)) : '')
  const rows = (head, list) =>
    [`| ${head.join(' | ')} |`, `|${head.map(() => '---').join('|')}|`, ...list.map((cells) => `| ${cells.join(' | ')} |`)].join('\n')
  const out = [
    frontmatter('Settings'),
    '# Settings',
    '',
    `Every setting in [production.env.reference](${repoLink('operate/reference/settings.md', INPUTS.envReference)}), by section, with the value the api takes when a setting is unset. The template says what each one does.`,
    '',
  ]
  for (const section of envSections(envReference)) {
    const list = section.assignments.map((a) => [name(a.name), defaults.has(a.name) ? value(defaults.get(a.name)) : '', value(a.value)])
    out.push(`## ${section.title}`, '', rows(['Setting', 'Api default', 'In the template'], list), '')
  }
  const others = operator.settings.filter((s) => !anchored.has(anchorOf(s.name)))
  if (others.length) {
    out.push('## Other api settings', '', 'The api reads these too; the template does not set them.', '')
    out.push(rows(['Setting', 'Api default'], others.map((s) => [name(s.name), value(s.default)])), '')
  }
  return out.join('\n')
}

// Event catalog.

function catalogEvents(catalog) {
  const events = []
  const dataOf = new Map()
  for (const [type, item] of Object.entries(catalog.webhooks ?? {})) {
    const family = type.split('.')[0]
    if (!FAMILIES[family]) throw new Error(`event ${type}: no page for the event family "${family}"`)
    const op = item.post ?? {}
    const { schema, example } = eventBody(catalog, type)
    if (example === undefined) throw new Error(`event ${type} has no example`)
    const data = unwrap(catalog, objectOf(catalog, schema).properties.data).s
    if (!Object.keys(objectOf(catalog, data).properties).length) throw new Error(`event ${type}: data has no properties`)
    if (dataOf.has(family) && JSON.stringify(dataOf.get(family)) !== JSON.stringify(data)) {
      throw new Error(`event ${type}: every ${family}.* event must share one data schema`)
    }
    dataOf.set(family, data)
    events.push({ type, family, summary: op.summary, description: op.description, example })
  }
  return { events, dataOf }
}

function eventPage(catalog, family, events, data) {
  const { title, statuses } = FAMILIES[family]
  const out = [
    frontmatter(title),
    `# ${title}`,
    '',
    `Every \`${family}.*\` event: the fields its \`data\` can carry, then each event with an example from the catalog.`,
    '',
    ...(statuses ? [`<StatusRail family="${family}" />`, ''] : []),
    '## Shared data {#data}',
    '',
    table(fieldRows(catalog, data, { resources: {} })),
    '',
  ]
  for (const e of events) {
    out.push(`## ${e.type} {#${e.type}}`, '')
    const text = e.description ?? e.summary
    if (text) out.push(prose(sentence(text.trim())), '')
    out.push(caption('Example · from the catalog'), '', fence('json', JSON.stringify(e.example, null, 2)), '')
  }
  return out.join('\n')
}

// The merchant contract: REST minus admin:* operations, plus the catalog's webhooks, minus what nothing uses.
export function mergedSpec(spec, catalog) {
  const doc = structuredClone(spec)
  for (const [path, item] of Object.entries(doc.paths ?? {})) {
    for (const method of METHODS) if (item[method] && isAdmin(item[method])) delete item[method]
    if (!METHODS.some((method) => item[method])) delete doc.paths[path]
  }
  doc.webhooks = structuredClone(catalog.webhooks)
  doc.components ??= {}
  for (const [kind, entries] of Object.entries(catalog.components ?? {})) {
    doc.components[kind] ??= {}
    for (const [name, value] of Object.entries(entries)) {
      const mine = doc.components[kind][name]
      if (mine !== undefined && JSON.stringify(mine) !== JSON.stringify(value)) {
        throw new Error(`components.${kind}.${name} differs between fiatless-v1.yaml and the event catalog`)
      }
      doc.components[kind][name] = structuredClone(value)
    }
  }
  const used = new Set()
  const visit = (node) => {
    if (!node || typeof node !== 'object') return
    if (typeof node.$ref === 'string' && !used.has(node.$ref)) {
      used.add(node.$ref)
      visit(ref(doc, node.$ref))
    }
    Object.values(node).forEach(visit)
  }
  visit(doc.paths)
  visit(doc.webhooks)
  for (const [kind, entries] of Object.entries(doc.components)) {
    if (kind === 'securitySchemes') continue
    for (const name of Object.keys(entries)) if (!used.has(`#/components/${kind}/${name}`)) delete entries[name]
  }
  const tags = new Set(Object.values(doc.paths).flatMap((item) => METHODS.flatMap((m) => item[m]?.tags ?? [])))
  if (doc.tags) doc.tags = doc.tags.filter((t) => tags.has(t.name))
  // YAML 1.1 quoting keeps timestamps and yes/no strings as strings for 1.1 readers too.
  return stringify(doc, { aliasDuplicateObjects: false, lineWidth: 0, version: '1.1' })
}

// Local search reads each page from disk; these sections prove the generated pages were indexed.
export async function assertSearchIndex(
  outDir,
  anchors = ['/api/wallets#createwallet', '/webhooks/events/payout#payout.failed', '/operate/reference/cli#recovery-begin'],
) {
  const dir = join(outDir, 'assets/chunks')
  const files = existsSync(dir) ? readdirSync(dir).filter((f) => f.startsWith('@localSearchIndexroot')) : []
  const ids = new Set()
  for (const file of files) {
    const { default: index } = await import(pathToFileURL(join(dir, file)).href)
    Object.values(JSON.parse(index).documentIds ?? {}).forEach((id) => ids.add(id))
  }
  const missing = anchors.filter((a) => !ids.has(a))
  if (missing.length) throw new Error(`the search index has no section ${missing.join(', ')}`)
}

export function render(inputs) {
  const { spec, catalog } = inputs
  const pages = apiPages(spec)
  const ctx = { base: spec.servers?.[0]?.url ?? '', resources: resources(spec, pages) }
  // Committed like the pages, so the index's link to it resolves on GitHub as on the site.
  const files = { 'api/index.md': indexPage(pages, ctx), 'openapi.yaml': mergedSpec(spec, catalog) }
  for (const page of pages) {
    files[`api/${page.slug}.md`] = [frontmatter(page.tag), `# ${page.tag}`, '', ...page.ops.map((op) => operation(spec, op, ctx))].join('\n')
  }
  const { events, dataOf } = catalogEvents(catalog)
  for (const family of Object.keys(FAMILIES)) {
    const own = events.filter((e) => e.family === family)
    if (own.length) files[`webhooks/events/${family}.md`] = eventPage(catalog, family, own, dataOf.get(family))
  }
  for (const e of events) files[`.generated/events/${e.type}.json`] = `${JSON.stringify(e.example, null, 2)}\n`
  files['.generated/errors.md'] = errorsTable(spec)
  files['operate/reference/http.md'] = httpPage(inputs.operatorSpec)
  files['operate/reference/cli.md'] = cliPage(inputs.operator.cli)
  files['operate/reference/alerts.md'] = alertsPage(inputs.alertRules)
  files['operate/reference/settings.md'] = settingsPage(inputs)
  return files
}

export function generate(inputs = loadInputs(), root = siteRoot) {
  const files = { ...render(inputs), '.generated/tokens.css': tokensCss() }
  for (const dir of GENERATED) rmSync(join(root, dir), { recursive: true, force: true })
  for (const [path, text] of Object.entries(files)) {
    mkdirSync(dirname(join(root, path)), { recursive: true })
    writeFileSync(join(root, path), text)
  }
  return files
}

if (process.argv[1] === fileURLToPath(import.meta.url)) generate()
