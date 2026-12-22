// Compares two orders of the corpus, first over all strings and then within each kind.
// Usage: node compare.mjs <reference order> <other order>
import { readFileSync } from 'node:fs'

const [reference, other] = process.argv.slice(2).map(path => readFileSync(path, 'utf8').trim().split('\n').map(line => JSON.parse(line)))
const compare = (name, a, b, examples) => {
  const place = new Map(b.map(([, s], i) => [s, i]))
  const moved = a.filter(([, s], i) => place.get(s) !== i).length
  const swapped = a.slice(1).flatMap(([, next], i) => (place.get(a[i][1]) > place.get(next) ? [[a[i][1], next]] : []))
  console.log(`| ${name.replaceAll('|', '\\|')} | ${a.length} | ${moved} (${(100 * moved / a.length).toFixed(1)}%) | ${swapped.length} of ${a.length - 1} (${(100 * swapped.length / (a.length - 1)).toFixed(1)}%) |`)
  if (swapped.length) examples.push([name, Array.from({ length: Math.min(5, swapped.length) }, (_, i) => swapped[Math.floor(i * swapped.length / 5)] ?? swapped[i])])
}
const examples = []
console.log('| strings | count | at another position | neighbours the other way round |\n| --- | --- | --- | --- |')
compare('all together', reference, other, [])
for (const kind of [...new Set(reference.map(([k]) => k))].sort()) compare(kind, reference.filter(([k]) => k === kind), other.filter(([k]) => k === kind), examples)
console.log('\nPairs in the order of the first file that the second file has the other way round:')
for (const [name, pairs] of examples) console.log(`\n${name}\n${pairs.map(([a, b]) => `  ${JSON.stringify(a)}  before  ${JSON.stringify(b)}`).join('\n')}`)
