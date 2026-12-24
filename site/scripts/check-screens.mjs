// Checks the built site (out/) on the screens of phones, tablets and desktops, in portrait and landscape, in WebKit (the
// engine of Safari) and Chromium: nothing past the edge, nothing on top of another in the header, targets large enough,
// and the menu and the search work.
//
//   pnpm check:screens [directory for screenshots]
//
// WEBKIT_PATH and CHROMIUM_PATH name a browser to use in place of the one Playwright installs.
import { createServer } from 'node:http'
import { mkdir, readFile } from 'node:fs/promises'
import { extname, join, normalize } from 'node:path'
import { fileURLToPath } from 'node:url'
import { chromium, webkit } from 'playwright-core'

const shots = process.argv[2]
const root = fileURLToPath(new URL('../out', import.meta.url))
// menu: the screen shows the menu button, and not the header's links
const screens = [
  { name: 'phone-small', width: 320, height: 568, touch: true, menu: true },
  { name: 'phone-small-landscape', width: 568, height: 320, touch: true, menu: true },
  { name: 'phone', width: 393, height: 852, touch: true, menu: true },
  { name: 'phone-landscape', width: 852, height: 393, touch: true, menu: true },
  { name: 'phone-large', width: 440, height: 956, touch: true, menu: true },
  { name: 'phone-large-landscape', width: 956, height: 440, touch: true, menu: true },
  { name: 'handheld', width: 600, height: 960, touch: true, menu: true },
  { name: 'handheld-landscape', width: 960, height: 600, touch: true, menu: false },
  { name: 'tablet', width: 820, height: 1180, touch: true, menu: false },
  { name: 'tablet-landscape', width: 1180, height: 820, touch: true, menu: false },
  { name: 'laptop', width: 1366, height: 768, touch: false, menu: false },
  { name: 'desktop', width: 1920, height: 1080, touch: false, menu: false },
  { name: 'desktop-portrait', width: 1080, height: 1920, touch: false, menu: false },
  { name: 'desktop-narrow-window', width: 480, height: 900, touch: false, menu: true },
]
const pages = ['/', '/docs/', '/docs/execution-model/', '/docs/guide/deployment/', '/docs/guide/loops/', '/docs/glossary/']

/** Runs in the page: what is wrong with its layout */
function layoutProblems() {
  const width = document.documentElement.clientWidth
  const problems = []
  const visible = (element) => {
    const box = element.getBoundingClientRect()
    return box.width > 0 && box.height > 0 && getComputedStyle(element).visibility !== 'hidden'
  }
  const scrolls = (element) => {
    for (let parent = element.parentElement; parent && parent !== document.body; parent = parent.parentElement) {
      if (/auto|scroll|hidden|clip/.test(getComputedStyle(parent).overflowX)) return true
    }
    return false
  }
  if (document.documentElement.scrollWidth > width) problems.push('the page scrolls horizontally')
  for (const element of document.querySelectorAll('body *')) {
    if (element.closest('dialog, .skip, svg') || !visible(element)) continue
    const box = element.getBoundingClientRect()
    if ((box.right > width + 1 || box.left < -1) && !scrolls(element)) {
      problems.push(`past the edge: ${element.tagName} ${element.className}`)
      break
    }
  }
  const items = [...document.querySelectorAll('.site-name, .header-nav a, .header-actions button, .header-actions > a')]
    .filter(visible)
    .map((element) => ({
      name: element.getAttribute('aria-label') ?? element.textContent,
      box: element.getBoundingClientRect(),
    }))
  for (const [at, { name, box }] of items.entries()) {
    if (box.width < 24 || box.height < 24) problems.push(`target under 24 px: ${name}`)
    for (const other of items.slice(at + 1)) {
      const apart =
        box.right <= other.box.left + 1 ||
        other.box.right <= box.left + 1 ||
        box.bottom <= other.box.top + 1 ||
        other.box.bottom <= box.top + 1
      if (!apart) problems.push(`"${name}" and "${other.name}" overlap`)
    }
  }
  return problems
}

async function checkScreen(browser, engine, screen, base) {
  const problems = []
  const context = await browser.newContext({
    viewport: { width: screen.width, height: screen.height },
    hasTouch: screen.touch,
    isMobile: screen.touch,
    deviceScaleFactor: 2,
  })
  const page = await context.newPage()
  let where = ''
  const report = (list) => {
    for (const problem of list) problems.push(`${engine} ${screen.name} ${where}: ${problem}`)
  }
  const press = async (locator) => {
    // At the place on the screen, as a person does: Playwright's own click scrolls the page first
    const box = await locator.boundingBox()
    if (!box) return report([`not shown, so it cannot be pressed: ${locator}`])
    const at = [box.x + box.width / 2, box.y + box.height / 2]
    await (screen.touch ? page.touchscreen.tap(...at) : page.mouse.click(...at))
  }
  const shoot = async (what) => {
    if (!shots) return
    const name = where.split('/').filter(Boolean).at(-1) ?? 'home'
    await page.screenshot({ path: join(shots, `${engine}-${screen.name}-${name}${what}.png`) })
  }
  // WebKit loses a tap on a button that React has not hydrated yet, and a slow machine hydrates after the network is idle
  const open = async (path) => {
    await page.goto(base + path, { waitUntil: 'networkidle' })
    await page
      .waitForFunction(
        () => Object.keys(document.querySelector('.menu-button')).some((key) => key.startsWith('__reactProps')),
        null,
        { timeout: 15_000 },
      )
      .catch(() => report(['React does not hydrate the page']))
  }
  page.on('pageerror', (error) => {
    // WebKit says this when the test leaves a page whose links are still being loaded ahead. Only for the site's own
    // address: a request to another one can really be refused
    const own = error.message.includes(`/${new URL(base).host}/`)
    const left = engine === 'webkit' && own && error.message.endsWith('due to access control checks.')
    if (!left) report([`error: ${error.message}`])
  })

  for (const path of pages) {
    where = path
    await open(path)
    report(await page.evaluate(layoutProblems))
    await shoot('')

    const search = await page.evaluate(() => {
      const box = (selector) => document.querySelector(selector).getBoundingClientRect()
      const [button, icon] = [box('.search-button'), box('.search-button svg')]
      // Without its text, the button is an icon
      return button.width < 60 ? Math.abs(icon.x + icon.width / 2 - button.x - button.width / 2) : 0
    })
    if (search > 1) report(['the search icon is not centred'])

    const button = page.locator('.menu-button')
    if ((await button.isVisible()) !== screen.menu) report([`menu button: want ${screen.menu ? 'shown' : 'hidden'}`])
    if ((await page.locator('.header-nav').isVisible()) === screen.menu) {
      report([`links of the header: want ${screen.menu ? 'hidden' : 'shown'}`])
    }
    if (!screen.menu || !(await button.isVisible())) continue

    const start = await page.evaluate(() => {
      window.scrollTo(0, 300)
      return window.scrollY
    })
    const box = await button.boundingBox()
    const icon = await button.locator('svg').boundingBox()
    const off = (axis, size) => Math.abs(icon[axis] + icon[size] / 2 - box[axis] - box[size] / 2)
    if (icon.width < 20 || off('x', 'width') > 1 || off('y', 'height') > 1) report(['the menu icon is not centred'])
    if (box.x + box.width > screen.width || box.y < 0) report(['the menu button is not on the screen'])

    await press(button)
    await page.waitForSelector('.menu-button[aria-expanded="true"]', { timeout: 3000 }).catch(() => report(['the menu does not open']))
    await page.waitForFunction(() => window.scrollY === 0, null, { timeout: 3000 }).catch(() => report(['the open menu is not at the top']))
    report(await page.evaluate(layoutProblems))
    report(
      await page.evaluate(() => {
        const found = []
        const links = [...document.querySelectorAll('.header-nav a, .sidebar a')].map((a) => a.getBoundingClientRect())
        if (links.some((link) => link.height === 0)) found.push('a link of the open menu is not shown')
        if (links.some((link) => link.height > 0 && link.height < 32)) found.push('a link of the open menu is under 32 px')
        const header = document.querySelector('.header-actions').getBoundingClientRect()
        if (links.length === 0) found.push('the open menu has no links')
        else if (links[0].top - header.bottom > 16) found.push('a gap above the first link of the open menu')
        return found
      }),
    )
    await shoot('-menu')

    // Turned with the menu open, and back
    await page.setViewportSize({ width: screen.height, height: screen.width })
    report((await page.evaluate(layoutProblems)).map((problem) => `turned with the menu open: ${problem}`))
    await page.setViewportSize({ width: screen.width, height: screen.height })

    await press(button)
    await page.waitForSelector('.menu-button[aria-expanded="false"]', { timeout: 3000 }).catch(() => report(['the menu does not close']))
    await page
      .waitForFunction((y) => Math.abs(window.scrollY - y) <= 2, start, { timeout: 3000 })
      .catch(async () => report([`closing the menu goes to ${await page.evaluate(() => window.scrollY)}, not ${start}`]))
  }

  where = 'search'
  await open('/')
  await press(page.locator('.search-button'))
  await page.locator('.search-input').fill('kill switch')
  await page.waitForSelector('.search-hit', { timeout: 10_000 }).catch(() => report(['no results']))
  report(
    await page.evaluate(() => {
      const found = []
      const box = document.querySelector('.search-dialog').getBoundingClientRect()
      if (box.left < 0 || box.right > window.innerWidth + 1 || box.top < 0 || box.bottom > window.innerHeight + 1) found.push('the dialog is not on the screen')
      if (matchMedia('(pointer: coarse)').matches) {
        for (const field of document.querySelectorAll('.search-dialog input, .search-dialog select')) {
          if (parseFloat(getComputedStyle(field).fontSize) < 16) found.push(`${field.tagName}: text under 16 px, Safari zooms in`)
        }
      }
      return found
    }),
  )
  await shoot('')
  await context.close()
  return problems
}

const types = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.json': 'application/json', '.wasm': 'application/wasm' }
const server = createServer(async (request, response) => {
  try {
    const path = normalize(decodeURIComponent(new URL(request.url, 'http://localhost').pathname))
    const data = await readFile(join(root, path.endsWith('/') ? `${path}index.html` : path))
    response.writeHead(200, { 'content-type': types[extname(path) || '.html'] ?? 'application/octet-stream' })
    response.end(data)
  } catch {
    response.writeHead(404).end()
  }
})
await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve))
if (shots) await mkdir(shots, { recursive: true })
const base = `http://127.0.0.1:${server.address().port}`
const engines = [
  ['webkit', webkit, process.env.WEBKIT_PATH],
  ['chromium', chromium, process.env.CHROMIUM_PATH],
]
const problems = (
  await Promise.all(
    engines.map(async ([engine, type, executablePath]) => {
      const browser = await type.launch(executablePath ? { executablePath } : {})
      const found = []
      // Four screens at a time
      const queue = [...screens]
      await Promise.all(
        Array.from({ length: 4 }, async () => {
          for (let screen = queue.shift(); screen; screen = queue.shift()) found.push(...(await checkScreen(browser, engine, screen, base)))
        }),
      )
      await browser.close()
      return found
    }),
  )
).flat()
// Safari on an iPhone enlarges text without this, and the WebKit of Playwright does not show it
const home = await (await fetch(`${base}/`)).text()
const sheets = [...home.matchAll(/href="([^"]+\.css)[^"]*"/g)].map((match) => match[1])
const styles = await Promise.all(sheets.map(async (sheet) => (await fetch(new URL(sheet, base))).text()))
if (!styles.some((text) => text.includes('-webkit-text-size-adjust:100%'))) {
  problems.push('stylesheet: no -webkit-text-size-adjust, see "browserslist" in package.json')
}
server.close()
for (const problem of problems) console.log(problem)
console.log(`${screens.length} screens, ${pages.length} pages, 2 engines: ${problems.length} problems`)
process.exit(problems.length > 0 ? 1 : 0)
