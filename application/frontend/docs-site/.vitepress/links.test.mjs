import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { readdirSync, readFileSync } from 'node:fs'
import { join, posix } from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

const repoRoot = fileURLToPath(new URL('../../../../', import.meta.url))
const SITE = 'application/frontend/docs-site/'
// Expected outputs of the generator's reduced fixture contracts: no page links them, and their alert links have no page.
const FIXTURES = `${SITE}.vitepress/fixtures/`

// Every tracked file; a copy with no git (an archive, a container) holds only tracked files, but for what installs and
// builds write.
function trackedFiles() {
  try {
    return execFileSync('git', ['ls-files', '-z'], { cwd: repoRoot, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] })
      .split('\0').filter(Boolean)
  } catch {
    const built = new Set(['node_modules', '.git', '.generated', '.adminforth', '.spa', 'dist', 'cache', '.temp'])
    const walk = (dir) => readdirSync(join(repoRoot, dir), { withFileTypes: true }).flatMap((entry) => {
      const path = dir ? `${dir}/${entry.name}` : entry.name
      if (entry.isDirectory()) return built.has(entry.name) ? [] : walk(path)
      return [path]
    })
    return walk('')
  }
}

// VitePress's own heading slug (vitepress/dist/node), which it also applies to every link's fragment.
const rSpecial = /[\s~`!@#$%^&*()\-_+=[\]{}|\\;:"'“”‘’<>,.?/]+/g
const sitePageSlug = (text) => text.normalize('NFKD').replace(/[̀-ͯ]/g, '').replace(/[\u0000-\u001f]/g, '')
  .replace(rSpecial, '-').replace(/-{2,}/g, '-').replace(/^-+|-+$/g, '').replace(/^(\d)/, '_$1').toLowerCase()
// GitHub's (github-slugger): lowercase, drop all but letters, marks, digits, connectors, spaces and hyphens.
const githubSlug = (text) => text.toLowerCase().replace(/[^\p{L}\p{M}\p{N}\p{Pc} -]/gu, '').replace(/ /g, '-')

// Markdown outside fenced code, a page's frontmatter skipped; inline code too, unless kept (a heading's text holds it).
function prose(text, keepCode = false) {
  const lines = text.replace(/^---\n[\s\S]*?\n---\n/, '').split('\n')
  let fence = ''
  return lines.map((line) => {
    const marker = /^\s*(`{3,}|~{3,})/.exec(line)?.[1]
    if (marker && (!fence || marker.startsWith(fence))) {
      fence = fence ? '' : marker
      return ''
    }
    return fence ? '' : keepCode ? line : line.replace(/`[^`]*`/g, '``')
  })
}

// Every id a page's headings and HTML give it, each heading slugged as the renderer that serves the linking page does.
function anchors(text, slug) {
  const ids = new Set()
  const seen = new Map()
  for (const line of prose(text, true)) {
    for (const [, id] of line.matchAll(/\sid="([^"]+)"/g)) ids.add(id)
    const heading = /^#{1,6}\s+(.*?)\s*#*\s*$/.exec(line)?.[1]
    if (heading === undefined) continue
    // An explicit {#id} is the heading's only id on the site.
    const explicit = /\s*\{#([^}\s]+)\}$/.exec(heading)
    if (explicit) {
      ids.add(explicit[1])
      continue
    }
    const base = slug(heading.replace(/\[([^\]]*)\]\([^)]*\)/g, '$1').replace(/<[^>]+>/g, '').replace(/[`*]/g, ''))
    const count = seen.get(base) ?? 0
    seen.set(base, count + 1)
    ids.add(count ? `${base}-${count}` : base)
  }
  return ids
}

// Every relative link of every page that does not resolve: to a tracked file, or a folder holding one, and a #fragment
// to a heading or an id in it. A page of the docs site resolves fragments as the site does; any other, as GitHub does.
// A root-absolute link fails too: GitHub resolves it against its own root. A console skill's links are console paths.
export function brokenLinks(pages, tracked) {
  const problems = []
  let checked = 0
  for (const [page, text] of pages) {
    const onSite = page.startsWith(SITE) && !page.startsWith(`${SITE}.vitepress/`)
    prose(text).forEach((line, index) => {
      const targets = [
        ...line.matchAll(/!?\[(?:[^[\]]|\[[^\]]*\])*\]\(\s*<?([^)\s>]+)>?(?:\s+(?:"[^"]*"|'[^']*'))?\s*\)/g),
        ...line.matchAll(/\s(?:href|src)="([^"]+)"/g),
      ].map((match) => match[1])
      for (const target of targets) {
        if (/^[a-z][a-z0-9+.-]*:/i.test(target) || (target.startsWith('/') && page.endsWith('/SKILL.md'))) continue
        checked++
        const at = `${page}:${index + 1}: ${target}`
        if (target.startsWith('/')) {
          problems.push(`${at}: a root-absolute link misses on GitHub; link the file relatively`)
          continue
        }
        const [path, fragment] = decodeURI(target).split('#', 2)
        const file = path ? posix.normalize(posix.join(posix.dirname(page), path)) : page
        if (!tracked.has(file) && ![...tracked].some((name) => name.startsWith(`${file}/`))) {
          problems.push(`${at}: ${file} is no tracked file`)
          continue
        }
        if (!fragment || !file.endsWith('.md')) continue
        const known = anchors(pages.get(file) ?? '', onSite ? sitePageSlug : githubSlug)
        if (!known.has(onSite ? sitePageSlug(fragment) : fragment.toLowerCase())) {
          problems.push(`${at}: ${file} has no heading or id #${fragment}`)
        }
      }
    })
  }
  return { checked, problems }
}

test('every relative link in every tracked page resolves to a tracked file and a heading in it', () => {
  const tracked = new Set(trackedFiles())
  const pages = new Map([...tracked].filter((path) => path.endsWith('.md') && !path.startsWith(FIXTURES))
    .map((path) => [path, readFileSync(join(repoRoot, path), 'utf8')]))
  const { checked, problems } = brokenLinks(pages, tracked)
  assert.ok(pages.size >= 60 && checked >= 200, `walked ${pages.size} pages and ${checked} links`)
  assert.deepEqual(problems, [])
})

test('a link to a missing file, a missing heading or an id another renderer gives is named; a sound one is not', () => {
  const pages = new Map([
    ['README.md', [
      '[ok](docs/guide.md#first-steps) [heading](docs/guide.md#5a-node-requirements) [gone](docs/missing.md)',
      '[typo](docs/guide.md#first-step) [folder](docs) [explicit](docs/guide.md#kept) `[code](docs/missing.md)`',
      '<img src="./logo.svg"> [site](/api/wallets) [web](https://example.com/x.md) [self](#readme)',
    ].join('\n')],
    ['docs/guide.md', '# Readme\n## First steps\n## 5A. Node requirements\n## Kept {#kept}\n```\n## Not a heading\n```\n'],
    [`${SITE}page.md`, '[site](./other.md#payout.failed) [github](./other.md#payoutfailed) [id](./other.md#ok)'],
    [`${SITE}other.md`, '## payout.failed\n<span id="ok"></span>\n[rules](/operate/downloads/alert-rules.yml)\n'],
    ['console/skills/SKILL.md', '[Receive](/admin/receive)'],
  ])
  const tracked = new Set([...pages.keys(), 'logo.svg'])
  pages.set('README.md', `# Readme\n${pages.get('README.md')}`)
  const { checked, problems } = brokenLinks(pages, tracked)
  assert.equal(checked, 13)
  assert.deepEqual(problems.map((problem) => problem.replace(/:\d+: /, ' ')), [
    'README.md docs/missing.md: docs/missing.md is no tracked file',
    'README.md docs/guide.md#first-step: docs/guide.md has no heading or id #first-step',
    'README.md /api/wallets: a root-absolute link misses on GitHub; link the file relatively',
    `${SITE}page.md ./other.md#payoutfailed: ${SITE}other.md has no heading or id #payoutfailed`,
    `${SITE}other.md /operate/downloads/alert-rules.yml: a root-absolute link misses on GitHub; link the file relatively`,
  ])
})
