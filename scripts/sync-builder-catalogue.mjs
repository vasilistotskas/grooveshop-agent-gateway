import { execFileSync } from 'node:child_process'
import { readFileSync, writeFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'

// The catalogue and the placement cases of the storefront's main branch,
// whatever its sibling checkout has out: fetch it there first.
const storefront = fileURLToPath(
  new URL('../../grooveshop-storefront-ui-node-nuxt', import.meta.url))
const published = path => execFileSync('git',
  ['-C', storefront, 'show', `origin/main:test/fixtures/builder/${path}`],
  { encoding: 'utf8', maxBuffer: 64 * 1024 * 1024 })

const fixtures = new URL('../testdata/fixtures/', import.meta.url)
const file = new URL('django/builder_catalogue_short.json', fixtures)

// Keep Django's limits and languages around the storefront's full catalogue.
const answer = JSON.parse(readFileSync(file, 'utf8'))
answer.catalogue = JSON.parse(published('catalogue/default.json'))
if (!Array.isArray(answer.catalogue.blocks) || !answer.catalogue.blocks.length)
  throw new Error('The storefront catalogue has no blocks')

writeFileSync(new URL('storefront/placement-cases.json', fixtures),
  published('placement-cases.json'))
writeFileSync(file, JSON.stringify(answer) + '\n')
