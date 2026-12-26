import { copyFileSync, readFileSync, writeFileSync } from 'node:fs'

const source = new URL(
  '../../grooveshop-storefront-ui-node-nuxt/test/fixtures/builder/', import.meta.url)
const fixtures = new URL('../testdata/fixtures/', import.meta.url)
const file = new URL('django/builder_catalogue_short.json', fixtures)

// Keep Django's limits and languages around the storefront's full catalogue.
const answer = JSON.parse(readFileSync(file, 'utf8'))
const design = new URL('catalogue/default.json', source)
answer.catalogue = JSON.parse(readFileSync(design, 'utf8'))
if (!Array.isArray(answer.catalogue.blocks) || !answer.catalogue.blocks.length)
  throw new Error('The storefront catalogue has no blocks')

copyFileSync(new URL('placement-cases.json', source),
  new URL('storefront/placement-cases.json', fixtures))
writeFileSync(file, JSON.stringify(answer) + '\n')
