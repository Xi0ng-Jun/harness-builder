// Node 24.20, no disk compiler cache or node_modules in the saved harness.
import { createRequire, registerHooks, stripTypeScriptTypes } from 'node:module'
import { readFileSync, realpathSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { layout } from './layout.mjs'

const [, , cli, ...args] = process.argv
if (!process.env.HB_HARNESS) throw Error('HB_HARNESS required')
const product = realpathSync(join(process.env.HB_HARNESS, 'product'))
const parts = layout(cli)
const url = path => pathToFileURL(path).href
const mounts = parts.map(p => ({prefix: url(join(p.dir, 'src')) + '/', root: join(product, p.repo, 'src')}))
const redirects = new Map(parts.flatMap(p => p.entries.map(e => [url(join(p.dir, 'lib', e + '.js')), url(join(p.dir, 'src', e + '.ts'))])))
const mountFor = u => mounts.find(m => u.startsWith(m.prefix))
// Upstream tsc inlines this const enum. Node's per-module transformer cannot
// inline across published packages; expose the pinned vendor declaration on the
// actual Cordis module (not a second copy of the plugin framework).
const require = createRequire(join(parts[0].dir, 'package.json'))
const cordis = url(require.resolve('@deepseek-ai/cordis'))
const fiber = readFileSync(require.resolve('@deepseek-ai/cordis/src/fiber.ts'), 'utf8')
const enumTs = fiber.match(/^export const enum FiberState \{[^}]+\}/m)?.[0]
if (!enumTs) throw Error('unexpected cordis FiberState declaration')
// Keep module *identity and resolution anchors* at their original package URLs so
// DSH's profile/peer resolution and resource lookups stay intact. Always read TS
// *bytes* from the mounted snapshot, including new relative TS imports. No fallback.
registerHooks({
  resolve(spec, context, next) {
    if (context.parentURL && spec.startsWith('.') && mountFor(context.parentURL)) {
      const candidate = new URL(spec, context.parentURL).href
      if (candidate.endsWith('.ts') && mountFor(candidate)) return {url: candidate, shortCircuit: true}
    }
    const result = next(spec, context)
    const target = redirects.get(result.url)
    return target ? {url: target, shortCircuit: true} : result
  },
  load(u, context, next) {
    if (u === cordis) return {format: 'module', shortCircuit: true, source: readFileSync(fileURLToPath(u), 'utf8') + '\n' + stripTypeScriptTypes(enumTs, {mode:'transform'})}
    const mount = mountFor(u)
    if (!mount || !u.endsWith('.ts')) return next(u, context)
    const name = fileURLToPath(u).slice(fileURLToPath(mount.prefix).length)
    const path = realpathSync(resolve(mount.root, name))
    if (!path.startsWith(mount.root + '/')) throw Error('source escapes snapshot: ' + path)
    return {format: 'module', shortCircuit: true, source: stripTypeScriptTypes(readFileSync(path, 'utf8'), {mode: 'transform', sourceUrl: url(path)})}
  },
})
process.argv = [process.execPath, join(parts[0].dir, 'lib/bin.js'), ...args]
const { runCli } = await import(url(join(parts[0].dir, 'src/bin.ts')))
await runCli()
