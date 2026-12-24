// Checks the built site (out/) before it is published: every link to a page of the site and every #anchor leads to a
// page and a heading that exist, and every link to a file of the repository on GitHub names a file that exists in the
// checkout. Exits with 1 and lists what is broken. Run after `pnpm build`, from site/.
import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs'
import { dirname, join } from 'node:path'

const OUT = 'out'
const REPOSITORY = /^https:\/\/github\.com\/descoped\/agent-loops\/(?:blob|tree)\/main\//

const pages = []
const walk = (dir) => {
  for (const name of readdirSync(dir)) {
    const path = join(dir, name)
    if (statSync(path).isDirectory()) walk(path)
    else if (name.endsWith('.html')) pages.push(path)
  }
}
walk(OUT)

const entities = { amp: '&', quot: '"', '#39': "'" }
const decode = (s) => s.replace(/&(amp|quot|#39);/g, (_, name) => entities[name])
const ids = new Map(pages.map((page) => [page, new Set([...readFileSync(page, 'utf8').matchAll(/\sid="([^"]+)"/g)].map((m) => m[1]))]))

const broken = []
for (const page of pages) {
  for (const [, raw] of readFileSync(page, 'utf8').matchAll(/href="([^"]+)"/g)) {
    const href = decode(raw)
    const repository = REPOSITORY.exec(href)
    if (repository) {
      const file = href.slice(repository[0].length).split(/[#?]/)[0]
      if (!existsSync(join('..', file))) broken.push(`${page}: ${href}`)
      continue
    }
    if (/^([a-z][a-z0-9+.-]*:)/i.test(href) || href.startsWith('/_next/') || href.startsWith('/icon.svg')) continue
    const [location, anchor] = href.split('#')
    const path = location.split('?')[0]
    const from = path.startsWith('/') ? join(OUT, path) : join(dirname(page), path)
    const target = path === '' ? page : path.endsWith('/') ? join(from, 'index.html') : from
    if (!existsSync(target) || statSync(target).isDirectory()) broken.push(`${page}: ${href}`)
    else if (anchor && !(ids.get(target) ?? new Set()).has(anchor)) broken.push(`${page}: ${href}`)
  }
}

if (broken.length > 0) {
  console.error(`${broken.length} broken links:\n${broken.join('\n')}`)
  process.exit(1)
}
console.log(`${pages.length} pages, every link resolves`)
