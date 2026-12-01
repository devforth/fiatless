import assert from 'node:assert/strict'
import { readdirSync } from 'node:fs'
import { join } from 'node:path'
import { after, test } from 'node:test'
import { createMarkdownRenderer, disposeMdItInstance } from 'vitepress'
import config, { REPO_URL, SITE_URL, siteUrl } from './config.mjs'
import { isGenerated, loadInputs, siteRoot } from './gen.mjs'

// The real config, on the real inputs: the checks the build runs are the ones the other tests prove.
const md = await createMarkdownRenderer(siteRoot, config.markdown)
after(() => disposeMdItInstance())
const page = (relativePath, src) => md.renderAsync(src, { path: join(siteRoot, relativePath), relativePath })

test('the site renders facts, refuses unknown names and highlights with the two-tone theme', async () => {
  const { facts, operator } = loadInputs()
  assert.match(await page('a.md', 'Kept {{ facts.idempotency_ttl_h }} h.'), new RegExp(`Kept ${facts.idempotency_ttl_h} h\\.`))
  assert.match(await page('operate/a.md', 'After {{ facts.fail_payout_overdue_h }} h.'), new RegExp(`After ${operator.facts.fail_payout_overdue_h} h\\.`))
  await assert.rejects(page('b.md', '{{ facts.nope }}'), /b\.md: \{\{ facts\.nope \}\} names no number or string/)
  await assert.rejects(page('c.md', 'Call `createWalet`.'), /c\.md: `createWalet` is not an operationId/)
  // Operator pages answer to the Go docs checks instead.
  await page('operate/run/tokens.md', 'Call `createWalet`.')
  assert.match(await page('d.md', '```json\n{"a": 1}\n```'), /shiki-themes fiatless-light fiatless-dark/)
  // Vue would read the braces as an expression and print nothing.
  assert.match(await page('e.md', 'An explorer URL holds `{{tx_id}}`.'), /<code v-pre="">\{\{tx_id\}\}<\/code>/)
})

test('the config carries the rails and the mark, and drops the footer links', () => {
  const { themeConfig } = config
  assert.deepEqual(Object.keys(themeConfig.rails), ['transaction', 'payout'])
  assert.match(themeConfig.mark, /fill="currentColor"/)
  assert.deepEqual(themeConfig.docFooter, { prev: false, next: false })
  assert.equal(config.appearance, 'force-auto')
})

test('the nav leads to the operator section, back to the landing in the same tab, and to the repository', () => {
  const nav = Object.fromEntries(config.themeConfig.nav.map((item) => [item.text, item]))
  assert.deepEqual(Object.keys(nav), ['Guides', 'Operators', 'API reference', 'Home', 'GitHub'])
  assert.equal(nav.Operators.link, '/operate/')
  assert.ok(!new RegExp(nav.Guides.activeMatch).test('/operate/run/tokens'))
  assert.deepEqual([nav.Home.link, nav.Home.target, nav.Home.noIcon], [SITE_URL, '_self', true])
  assert.deepEqual([nav.GitHub.link, nav.GitHub.target], [REPO_URL, undefined])
})

test('a build links Home to DOCS_SITE_URL or the docs root, and only dev to the local landing', () => {
  assert.equal(SITE_URL, siteUrl(process.env))
  assert.equal(siteUrl({ NODE_ENV: 'production' }), '/')
  assert.equal(siteUrl({ NODE_ENV: 'production', DOCS_SITE_URL: 'https://example.org/' }), 'https://example.org/')
  assert.equal(siteUrl({}), 'http://127.0.0.1:28808/')
})

test('every operator page is in the sidebar, and every sidebar link has its page', () => {
  const links = []
  const walk = (items) => items.forEach((item) => (item.link && links.push(item.link), walk(item.items ?? [])))
  walk(config.themeConfig.sidebar['/operate/'])
  const file = (link) => `${link.slice(1)}${link.endsWith('/') ? 'index' : ''}.md`
  const pages = readdirSync(join(siteRoot, 'operate'), { recursive: true })
    .filter((path) => path.endsWith('.md'))
    .map((path) => `operate/${path}`)
  const written = pages.filter((path) => !isGenerated(path))
  const generated = ['operate/reference/alerts.md', 'operate/reference/cli.md', 'operate/reference/http.md', 'operate/reference/settings.md']
  assert.deepEqual([...new Set(links.map(file))].sort(), [...written, ...generated].sort())
  assert.equal(links.length, new Set(links).size)
})
