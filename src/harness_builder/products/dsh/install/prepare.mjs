// Materialize only locked source files, never .git, profile data, dependencies or secrets.
import { layout, commit, version } from './layout.mjs'
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { readFileSync, writeFileSync, mkdirSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
const [, , mode, from, to, ...extra] = process.argv
if (!from || !to || extra.length || !['--git','--npm'].includes(mode)) throw Error('usage: node prepare.mjs (--git CHECKOUT | --npm CLI_DIRECTORY) NEW_PRODUCT_DIRECTORY')
const pins = JSON.parse(readFileSync(new URL('./source-lock.json', import.meta.url)))
const files = new Map()
if (mode === '--git') {
  const git = (...args) => execFileSync('git', ['-C', from, ...args])
  if (git('rev-parse', 'HEAD').toString().trim() !== commit) throw Error('checkout must be pinned to ' + commit)
  for (const name of Object.keys(pins)) files.set(name, git('show', commit + ':' + name))
  files.set('LICENSE', git('show', commit + ':LICENSE'))
} else {
  for (const {repo, dir} of layout(from)) {
    for (const name of Object.keys(pins).filter(n => n.startsWith(repo + '/'))) files.set(name, readFileSync(join(dir, name.slice(repo.length))))
  }
  files.set('LICENSE', readFileSync(join(from, 'LICENSE')))
}
for (const [name, sha] of Object.entries(pins)) {
  if (createHash('sha256').update(files.get(name)).digest('hex') !== sha) throw Error('baseline mismatch: ' + name)
}
const dst = resolve(to)
mkdirSync(dst) // fail if it already exists: never overwrite an edited snapshot
for (const [name, bytes] of files) {
  mkdirSync(dirname(join(dst, name)), {recursive:true}); writeFileSync(join(dst, name), bytes, {flag:'wx'})
}
console.log(`${Object.keys(pins).length} pinned TS files, DSH ${version}, ${dst}`)
