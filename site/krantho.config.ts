import { defineKranthoConfig } from '@krantho/config'

const description =
  'Go library for LLM agent loops with budgets, kill switches, independent verification, idempotent runs and ' +
  'confined tools.'

const basePath = (process.env.BASE_PATH || '').replace(/\/$/, '')

/**
 * The site of agent-loops: a landing page and the documentation. The documentation pages are the markdown files in
 * ../docs, the same files GitHub shows in the repository. The Pages workflow sets KRANTHO_SITE_BASE_URL to
 * https://al.descoped.io; its path is the path every page is served under.
 */
export default defineKranthoConfig({
  site: {
    domain: 'localhost',
    name: 'Agent Loops',
    alternateName: 'agent-loops',
    description,
    language: 'en',
    baseUrl: `http://localhost:3000${basePath}`,
  },
  // The folder whose git history dates each page
  paths: { contentDir: '../docs' },
  // The markdown files are the content: no database, every page written at build
  persistence: { provider: 'filesystem' },
  cache: { pages: 'none' },
  // The docs may hold @-names (Go module versions such as @latest): no @field substitution
  content: { atNotation: false },
  // The structured data each page carries
  seo: {
    identity: 'SoftwareApplication',
    site: {
      entities: [
        {
          '@type': 'SoftwareApplication',
          properties: {
            name: 'Agent Loops',
            alternateName: 'agent-loops',
            url: 'https://al.descoped.io',
            description,
            applicationCategory: 'DeveloperApplication',
            programmingLanguage: ['Go'],
            license: 'https://github.com/descoped/agent-loops/blob/main/LICENSE',
            author: { '@type': 'Organization', name: 'Descoped', url: 'https://descoped.io' },
          },
        },
      ],
    },
    collections: { docs: ['TechArticle'], guide: ['TechArticle'], developer: ['TechArticle'] },
  },
})
