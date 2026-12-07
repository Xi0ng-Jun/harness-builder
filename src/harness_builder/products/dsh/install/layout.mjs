import { createRequire } from 'node:module'
import { dirname, join } from 'node:path'
import { readFileSync, realpathSync } from 'node:fs'

export const version = '0.2.2-rc.3'
export const commit = '38a6a5c965aa99ab525161efb7cc5cf1fe62fced'
// A deliberately bounded editable face. Keep this list with the immutable launcher,
// not in developer-controlled metadata. Entries map npm artifacts to upstream paths.
const packages = [
  ['dsh', 'apps/cli', ['bin', 'profile-boot']],
  ['dsh-agent-loop', 'packages/core/agent-loop', ['index']],
  ['dsh-headless', 'packages/bundle/headless', ['index', 'startup']],
  ['dsh-tool-bash', 'packages/shell/tool-bash', ['index']],
  ['dsh-compaction-basic', 'packages/compaction/compaction-basic', ['index']],
  ['dsh-agent-instructions', 'packages/context/agent-instructions', ['index']],
  ['dsh-system-prompt', 'packages/core/system-prompt', ['index']],
  ['dsh-agent-tool-presentation', 'packages/core/agent-tool-presentation', ['index']],
]
export function layout(cli) {
  const root = realpathSync(cli)
  const require = createRequire(join(root, 'package.json'))
  return packages.map(([short, repo, entries]) => {
    const name = '@deepseek-ai/' + short
    const dir = short === 'dsh' ? root : dirname(require.resolve(name + '/package.json'))
    const meta = JSON.parse(readFileSync(join(dir, 'package.json'), 'utf8'))
    if (meta.name !== name || meta.version !== version || meta.repository.directory !== repo) {
      throw Error(`wrong ${name} artifact in ${dir}; require ${version} (${repo})`)
    }
    return {name, repo, entries, dir}
  })
}
