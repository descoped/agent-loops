'use client'

import Link from 'next/link'
import { useRouter } from 'next/navigation'
import { useCallback, useEffect, useId, useRef, useState } from 'react'

/** What Pagefind's script gives (`pagefind/pagefind.js`, written into out/ by `pagefind --site out` after the build) */
interface Pagefind {
  options(options: Record<string, unknown>): Promise<void>
  init(): Promise<void>
  filters(): Promise<Record<string, Record<string, number>>>
  debouncedSearch(
    term: string,
    options?: { filters?: Record<string, string> },
    timeout?: number,
  ): Promise<PagefindSearch | null>
}

interface PagefindSearch {
  results: { id: string; data: () => Promise<PagefindPage> }[]
  unfilteredResultCount: number
  totalFilters?: Record<string, Record<string, number>>
}

interface PagefindPage {
  url: string
  excerpt: string
  meta: { title?: string }
  filters: Record<string, string[]>
  sub_results: { title: string; url: string; excerpt: string; locations?: number[] }[]
}

/** One line of the results: a page, or a section of the page above it (`sub`) */
interface Option {
  key: string
  url: string
  title: string
  excerpt: string
  group?: string
  sub: boolean
}

/** The pages a search shows at most, and the sections of each */
const PAGES = 10
const SECTIONS = 3

type Status = 'idle' | 'loading' | 'ready' | 'unavailable' | 'failed'

/** The options of a page's result: the page, then its best sections (most matches first, shown in page order) */
function optionsOf(page: PagefindPage): Option[] {
  const sections = page.sub_results
    .map((section, at) => ({ section, at, weight: section.locations?.length ?? 0 }))
    // A section is a heading's: the page's own heading (its h1, or the text before its first heading) is the page
    .filter(({ section }) => section.url.includes('#') && section.title !== page.meta.title)
    .sort((a, b) => b.weight - a.weight)
    .slice(0, SECTIONS)
    .sort((a, b) => a.at - b.at)
  // The page's excerpt is from its best section; shown once, with that section
  const repeated = sections.some(({ section }) => section.excerpt === page.excerpt)
  return [
    {
      key: page.url,
      url: page.url,
      title: page.meta.title ?? page.url,
      excerpt: repeated ? '' : page.excerpt,
      ...(page.filters.group?.[0] ? { group: page.filters.group[0] } : {}),
      sub: false,
    },
    ...sections.map(({ section }) => ({
      key: section.url,
      url: section.url,
      title: section.title,
      excerpt: section.excerpt,
      sub: true,
    })),
  ]
}

const isEditable = (target: EventTarget | null): boolean =>
  target instanceof HTMLElement &&
  (target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(target.tagName))

/**
 * Search of the documentation: a button in the header, and a dialog that opens with it, with Cmd-K or Ctrl-K, or with
 * "/". The index is Pagefind's, built from out/ after `next build`; its script is loaded on the first open, from under
 * the site's base path. The query is a combobox whose results are a list moved through with the arrow keys and opened
 * with Enter; each result is a page (its title, its sidebar group and an excerpt with the match marked) and its best
 * sections, which lead to their headings. A select narrows the results to one sidebar group. Under `pnpm dev` there is
 * no index, and the dialog says so.
 */
export function Search({ basePath, groups }: { basePath: string; groups: string[] }): React.ReactElement {
  const router = useRouter()
  const dialog = useRef<HTMLDialogElement>(null)
  const input = useRef<HTMLInputElement>(null)
  const list = useRef<HTMLUListElement>(null)
  const opener = useRef<HTMLElement | null>(null)
  const pagefind = useRef<Promise<Pagefind> | null>(null)
  const asked = useRef(0)
  const id = useId()
  const [status, setStatus] = useState<Status>('idle')
  const [query, setQuery] = useState('')
  const [group, setGroup] = useState('')
  const [options, setOptions] = useState<Option[]>([])
  const [pages, setPages] = useState(0)
  const [counts, setCounts] = useState<{ all: number; groups: Record<string, number> } | null>(null)
  const [active, setActive] = useState(0)
  const [shortcut, setShortcut] = useState('Ctrl K')

  useEffect(() => {
    const platform =
      (navigator as Navigator & { userAgentData?: { platform?: string } }).userAgentData?.platform ?? navigator.platform
    if (/Mac|iPhone|iPad|macOS|iOS/i.test(platform)) setShortcut('⌘K')
  }, [])

  const load = useCallback((): void => {
    if (pagefind.current) return
    if (process.env.NODE_ENV === 'development') {
      setStatus('unavailable')
      return
    }
    setStatus('loading')
    // Pagefind's own script, beside the pages in out/: not a module of the bundle, so the bundler leaves it alone
    const url = `${basePath}/pagefind/pagefind.js`
    pagefind.current = (import(/* webpackIgnore: true */ /* turbopackIgnore: true */ url) as Promise<Pagefind>).then(
      async (module) => {
        // The results' addresses without the base path, which Next's links add (Pagefind would add it too, from the
        // script's address); a word that is the whole term ranks above one it is a part of
        await module.options({ baseUrl: '/', excerptLength: 24, ranking: { termSimilarity: 3 } })
        await module.init()
        // Loaded once, so that each search tells how many results each group has
        await module.filters()
        return module
      },
    )
    pagefind.current.then(
      () => setStatus('ready'),
      () => {
        pagefind.current = null
        setStatus('failed')
      },
    )
  }, [basePath])

  const open = useCallback((): void => {
    const element = dialog.current
    if (!element || element.open) return
    opener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null
    element.showModal()
    input.current?.select()
    load()
  }, [load])

  const close = useCallback((): void => {
    dialog.current?.close()
  }, [])

  // Cmd-K or Ctrl-K opens and closes the dialog anywhere; "/" opens it where the reader is not typing
  useEffect(() => {
    const onKey = (event: KeyboardEvent): void => {
      if ((event.metaKey || event.ctrlKey) && !event.altKey && event.key.toLowerCase() === 'k') {
        event.preventDefault()
        if (dialog.current?.open) close()
        else open()
      } else if (event.key === '/' && !event.metaKey && !event.ctrlKey && !event.altKey && !isEditable(event.target)) {
        if (dialog.current?.open) return
        event.preventDefault()
        open()
      }
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [open, close])

  // The focus goes back to where it was when the dialog closes, by any way
  useEffect(() => {
    const element = dialog.current
    const onClose = (): void => {
      opener.current?.focus()
      opener.current = null
    }
    element?.addEventListener('close', onClose)
    return () => element?.removeEventListener('close', onClose)
  }, [])

  // Each query, or group, asks the index once the reader stops typing; an answer to an older question is dropped
  useEffect(() => {
    if (status !== 'ready' || !pagefind.current) return
    const term = query.trim()
    const number = ++asked.current
    if (!term) {
      setOptions([])
      setPages(0)
      setCounts(null)
      return
    }
    void pagefind.current
      .then(async (module) => {
        const search = await module.debouncedSearch(term, group ? { filters: { group } } : {}, 120)
        if (!search || number !== asked.current) return
        const found = await Promise.all(search.results.slice(0, PAGES).map((result) => result.data()))
        if (number !== asked.current) return
        setOptions(found.flatMap(optionsOf))
        setPages(search.results.length)
        setCounts({ all: search.unfilteredResultCount, groups: search.totalFilters?.group ?? {} })
        setActive(0)
      })
      .catch(() => {
        if (number !== asked.current) return
        setOptions([])
        setPages(0)
        setCounts(null)
        setStatus('failed')
      })
  }, [query, group, status])

  // The active result stays in view as the arrow keys move it
  useEffect(() => {
    list.current?.querySelector('[aria-selected="true"]')?.scrollIntoView({ block: 'nearest' })
  }, [active, options])

  const go = (option: Option | undefined): void => {
    if (!option) return
    close()
    router.push(option.url)
  }

  const onInputKey = (event: React.KeyboardEvent<HTMLInputElement>): void => {
    if (options.length === 0) return
    if (event.key === 'ArrowDown') {
      event.preventDefault()
      setActive((at) => (at + 1) % options.length)
    } else if (event.key === 'ArrowUp') {
      event.preventDefault()
      setActive((at) => (at - 1 + options.length) % options.length)
    } else if (event.key === 'Enter') {
      event.preventDefault()
      go(options[active])
    }
  }

  // Tab stays in the dialog: from its last control to its first, and back
  const onDialogKey = (event: React.KeyboardEvent<HTMLDialogElement>): void => {
    if (event.key !== 'Tab' || !dialog.current) return
    const controls = [...dialog.current.querySelectorAll<HTMLElement>('input, select, button')].filter(
      (control) => !control.hasAttribute('disabled'),
    )
    const first = controls[0]
    const last = controls.at(-1)
    if (event.shiftKey && document.activeElement === first) {
      event.preventDefault()
      last?.focus()
    } else if (!event.shiftKey && document.activeElement === last) {
      event.preventDefault()
      first?.focus()
    }
  }

  const term = query.trim()
  const listId = `${id}-results`
  const optionId = (at: number): string => `${id}-option-${at}`
  const message =
    status === 'unavailable'
      ? null
      : status === 'failed'
        ? 'Search could not be loaded.'
        : status === 'loading' && term
          ? 'Loading the index…'
          : term && status === 'ready' && counts
            ? pages === 0
              ? `Nothing found for “${term}”${group ? ` in ${group}` : ''}.`
              : `${pages} ${pages === 1 ? 'page' : 'pages'}${pages > PAGES ? `, the first ${PAGES} shown` : ''}`
            : ''

  return (
    <>
      <button
        type="button"
        className="search-button"
        aria-haspopup="dialog"
        aria-keyshortcuts="Meta+K Control+K /"
        aria-label="Search the documentation"
        onClick={open}
      >
        <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true">
          <circle cx="11" cy="11" r="6.5" />
          <path d="M20 20l-4.2-4.2" />
        </svg>
        <span className="search-button-text">Search</span>
        <kbd className="search-button-key" aria-hidden="true">
          {shortcut}
        </kbd>
      </button>
      <dialog ref={dialog} className="search-dialog" aria-label="Search the documentation" onKeyDown={onDialogKey}>
        <div className="search-head">
          <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true">
            <circle cx="11" cy="11" r="6.5" />
            <path d="M20 20l-4.2-4.2" />
          </svg>
          <input
            ref={input}
            className="search-input"
            type="text"
            inputMode="search"
            enterKeyHint="go"
            autoComplete="off"
            autoCorrect="off"
            spellCheck={false}
            placeholder="Search the documentation"
            aria-label="Search the documentation"
            role="combobox"
            aria-autocomplete="list"
            aria-controls={listId}
            aria-expanded={options.length > 0}
            aria-activedescendant={options.length > 0 ? optionId(active) : undefined}
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            onKeyDown={onInputKey}
          />
          <button type="button" className="search-close" onClick={close}>
            Close
          </button>
        </div>
        <div className="search-filter">
          <label htmlFor={`${id}-group`}>In</label>
          <select id={`${id}-group`} value={group} onChange={(event) => setGroup(event.target.value)}>
            <option value="">All sections{counts && term ? ` (${counts.all})` : ''}</option>
            {groups.map((name) => (
              <option key={name} value={name}>
                {name}
                {counts && term ? ` (${counts.groups[name] ?? 0})` : ''}
              </option>
            ))}
          </select>
        </div>
        {status === 'unavailable' ? (
          <p className="search-note">
            Search works on the built site: run <code>pnpm build</code>, then serve <code>out/</code>. Under{' '}
            <code>pnpm dev</code> there is no index.
          </p>
        ) : (
          <p className="search-status" role="status">
            {message}
          </p>
        )}
        <ul ref={list} id={listId} className="search-results" role="listbox" aria-label="Results">
          {options.map((option, at) => (
            <li
              key={option.key}
              id={optionId(at)}
              role="option"
              aria-selected={at === active}
              className={option.sub ? 'search-hit search-hit-sub' : 'search-hit'}
              onMouseMove={() => setActive(at)}
            >
              <Link href={option.url} tabIndex={-1} onClick={close}>
                <span className="search-hit-head">
                  <span className="search-hit-title">{option.title}</span>
                  {option.group && <span className="search-hit-group">{option.group}</span>}
                </span>
                {/* Pagefind's excerpt: the page's text with its entities escaped, and <mark> around each match */}
                {option.excerpt && (
                  <span className="search-hit-excerpt" dangerouslySetInnerHTML={{ __html: option.excerpt }} />
                )}
              </Link>
            </li>
          ))}
        </ul>
        <p className="search-keys" aria-hidden="true">
          <kbd>↑</kbd> <kbd>↓</kbd> to move, <kbd>Enter</kbd> to open, <kbd>Esc</kbd> to close
        </p>
      </dialog>
    </>
  )
}
