import assert from 'node:assert/strict'
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import test from 'node:test'
import { siteRoot } from './gen.mjs'

// A restored copy holds nothing by itself: recovery-begin must declare it before the api serves again, or a payout sent
// after the copy was taken can be sent twice.
const RESTORE = /\bpg_restore\b|\btar\b.*\s(-[a-zA-Z]*x[a-zA-Z]*|--extract)\b|\b(cat|zcat|gunzip|xzcat|zstdcat)\b.*\|.*\bpsql\b|\bpsql\b.*(\s-f\s*\S+\.sql|<\s*\S+\.sql)/
const DECLARE = /\brecovery-begin\b/
// A start of the api: docker start, a docker run that is no one-off and no bare PostgreSQL, or a compose up.
const START = /\bdocker\s+start\b|\bdocker\s+run\b(?!.*\s--rm\b)(?!.*\spostgres:)|\b(docker\s+compose|dc)\b.*\sup\b/
const RESTORED_VOLUME = /\s(-v|--volume)\s+\S*restor\S*:/
const SHELL = /^\s*(`{3,}|~{3,})\s*(sh|bash|shell|zsh|console)?\s*$/

// Each command of the page's shell blocks, in order, a line continued with \ joined to the next.
function commands(text) {
  const out = []
  let fence = null
  const lines = text.split('\n')
  for (let i = 0; i < lines.length; i++) {
    const marker = /^\s*(`{3,}|~{3,})/.exec(lines[i])?.[1]
    if (marker && fence === null) {
      fence = SHELL.test(lines[i]) ? marker : ''
      continue
    }
    if (marker && (fence === '' || marker.startsWith(fence))) {
      fence = null
      continue
    }
    if (!fence || /^\s*#/.test(lines[i])) continue
    let command = lines[i]
    const line = i + 1
    while (command.endsWith('\\') && i + 1 < lines.length) command = `${command.slice(0, -1)} ${lines[++i]}`
    out.push({ line, command })
  }
  return out
}

export function undeclaredRestores(page, text) {
  const problems = []
  let restored = null
  for (const { line, command } of commands(text)) {
    if (DECLARE.test(command)) restored = null
    else if (RESTORE.test(command)) restored ??= line
    else if (START.test(command)) {
      if (RESTORED_VOLUME.test(command)) problems.push(`${page}:${line}: the api starts on a restored volume before recovery-begin declares it`)
      else if (restored) problems.push(`${page}:${restored}: the api serves this restore (line ${line}) before recovery-begin declares it`)
      restored = null
    }
  }
  if (restored) problems.push(`${page}:${restored}: no recovery-begin declares this restore`)
  return problems
}

// The site's pages: no dependency, build or fixture folder.
const sitePages = (dir = '') => readdirSync(join(siteRoot, dir), { withFileTypes: true }).flatMap((entry) => {
  const path = dir ? `${dir}/${entry.name}` : entry.name
  if (entry.isDirectory()) return entry.name === 'node_modules' || entry.name.startsWith('.') ? [] : sitePages(path)
  return path.endsWith('.md') ? [path] : []
})

test('every restore a page shows is declared before the api serves it', () => {
  const pages = sitePages()
  const restoring = pages.filter((path) => commands(readFileSync(join(siteRoot, path), 'utf8')).some(({ command }) => RESTORE.test(command)))
  assert.ok(restoring.includes('operate/run/backups-and-recovery.md'), `the restore pages moved: ${restoring.join(', ')}`)
  assert.deepEqual(pages.flatMap((path) => undeclaredRestores(path, readFileSync(join(siteRoot, path), 'utf8'))), [])
})

test('a restore the api serves undeclared fails, and one declared first passes', () => {
  const block = (...lines) => ['```sh', ...lines, '```'].join('\n')
  const tar = 'docker run --rm --user 0 -v data-restored:/var/lib/fiatless --entrypoint tar <image> \\\n  -xzf /backup/data.tar.gz'
  const declare = 'fiatless-cli recovery-begin -recovery-point <t> -operator me -reason copy'
  assert.deepEqual(undeclaredRestores('ok.md', [
    block('docker stop fiatless', 'docker run --rm --volumes-from fiatless --entrypoint tar <image> -czf /b/d.tar.gz .', 'docker start fiatless'),
    block('docker run -d --name restore --network none <image>', 'docker exec -i restore pg_restore -d fiatless < x.dump'),
    'Then declare it:',
    block(declare, 'docker start fiatless'),
  ].join('\n')), [])
  assert.deepEqual(undeclaredRestores('a.md', block(tar, 'docker start fiatless')),
    ['a.md:2: the api serves this restore (line 4) before recovery-begin declares it'])
  assert.deepEqual(undeclaredRestores('b.md', block('docker exec -i db pg_restore -d fiatless < x.dump', 'dc up -d')),
    ['b.md:2: the api serves this restore (line 3) before recovery-begin declares it'])
  assert.deepEqual(undeclaredRestores('c.md', block('gunzip -c x.sql.gz | psql -d fiatless')), ['c.md:2: no recovery-begin declares this restore'])
  for (const plain of ['psql -d fiatless < x.sql', 'psql -d fiatless -f x.sql', 'cat x.sql | psql -d fiatless']) {
    assert.deepEqual(undeclaredRestores('p.md', block(plain)), ['p.md:2: no recovery-begin declares this restore'], plain)
  }
  // A query piped into psql restores nothing.
  assert.deepEqual(undeclaredRestores('q.md', block("echo 'SELECT 1' | psql -d fiatless")), [])
  assert.deepEqual(undeclaredRestores('d.md', block('docker run -d --name fiatless -v fiatless-restored:/var/lib/fiatless <image>')),
    ['d.md:2: the api starts on a restored volume before recovery-begin declares it'])
  // A plain database started to read the old copy is no api.
  assert.deepEqual(undeclaredRestores('e.md', block('docker run -d -v db_before_restore:/var/lib/postgresql postgres:19', declare)), [])
})
