import assert from 'node:assert/strict'
import { mkdtempSync, readdirSync, readFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { after, test } from 'node:test'
import { createMarkdownRenderer, disposeMdItInstance } from 'vitepress'
import config, { REPO_URL, writeMoved } from './config.mjs'
import { isGenerated, loadInputs, siteRoot } from './gen.mjs'

// The real config, on the real inputs: the checks the build runs are the ones the other tests prove.
const md = await createMarkdownRenderer(siteRoot, config.markdown)
after(() => disposeMdItInstance())
const page = (relativePath, src) => md.renderAsync(src, { path: join(siteRoot, relativePath), relativePath })

test('the site renders facts, refuses unknown names and highlights with the two-tone theme', async () => {
  const { facts, operator } = loadInputs()
  assert.match(await page('a.md', 'Kept {{ facts.webhook_replay_days }} days.'), new RegExp(`Kept ${facts.webhook_replay_days} days\\.`))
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

test('the nav leads to the guides, the operator section, the API reference and the repository, and to no landing', () => {
  const nav = Object.fromEntries(config.themeConfig.nav.map((item) => [item.text, item]))
  assert.deepEqual(Object.keys(nav), ['Guides', 'Operators', 'API reference', 'GitHub'])
  assert.equal(nav.Operators.link, '/operate/')
  assert.ok(!new RegExp(nav.Guides.activeMatch).test('/operate/run/tokens'))
  assert.deepEqual([nav.GitHub.link, nav.GitHub.target], [REPO_URL, undefined])
})

test('a link to a repository file the site serves is its download, and one it does not serve fails the page', async () => {
  const html = await page('operate/reference/alerts.md', '[rules](../../../../deploy/alert-rules.yml) [cli](../../../../deploy/fiatless-cli#top)')
  assert.match(html, /<a href="\/operate\/downloads\/alert-rules\.yml" download="">rules<\/a>/)
  assert.match(html, /<a href="\/operate\/downloads\/fiatless-cli" download="">cli<\/a>/)
  assert.match(await page('api/index.md', '[spec](../openapi.yaml) [page](./wallets.md)'), /href="\.\.\/openapi\.yaml"/)
  await assert.rejects(page('operate/run/x.md', '[spec](../../../../backend/api/fiatless-v1.yaml)'),
    /operate\/run\/x\.md: \.\.\/\.\.\/\.\.\/\.\.\/backend\/api\/fiatless-v1\.yaml leaves the docs site, which serves no copy of application\/backend\/api\/fiatless-v1\.yaml/)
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

test('the address of a page that moved opens the section that holds its text now', () => {
  const outDir = mkdtempSync(join(tmpdir(), 'moved-'))
  after(() => rmSync(outDir, { recursive: true }))
  writeMoved(outDir)
  for (const [address, page, id] of [
    ['operate/requirements', 'operate/index.md', 'requirements'],
    ['operate/install/build-images', 'operate/install/deploy.md', 'build'],
  ]) {
    const [, target] = readFileSync(join(outDir, `${address}.html`), 'utf8').match(/http-equiv="refresh" content="0; url=([^"]+)"/)
    const opened = new URL(target, `https://docs.test/${address}`)
    assert.equal(opened.pathname, `/${page.replace(/(index)?\.md$/, '')}`)
    assert.equal(opened.hash, `#${id}`)
    assert.match(readFileSync(join(siteRoot, page), 'utf8'), new RegExp(`^#+ .*\\{#${id}\\}$`, 'm'))
  }
})
