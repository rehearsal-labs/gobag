// Prints about 20,000 different strings as JSON lines of [kind, string]. The seed is fixed, so every
// machine sorts the same strings.
let state = 20261223
const random = () => {
  state = (state + 0x6d2b79f5) | 0
  let t = Math.imul(state ^ (state >>> 15), 1 | state)
  t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t
  return ((t ^ (t >>> 14)) >>> 0) / 4294967296
}
const below = n => Math.floor(random() * n)
const pick = list => list[below(list.length)]
const many = (from, to, make) => Array.from({ length: from + below(to - from + 1) }, make)
const letters = (from, to) => many(from, to, () => String.fromCodePoint(from26())).join('')
const from26 = () => 97 + below(26)
const inRange = (first, last) => String.fromCodePoint(first + below(last - first + 1))
const capital = s => s.charAt(0).toUpperCase() + s.slice(1)

const words = 'queue job user order email retry send default high low priority test event invoice export sync a b aa ab report mail push cron daily item data key id type status my new old'.split(' ')
const word = () => (below(4) ? pick(words) : letters(1, 7))
const part = () => (below(4) ? word() : String(below(120)))
const latin = 'éèêëàâäáãåçñöôóòõøüûúùíìîïýÿœæßšžčćđłńśźżğıőűÉÈÀÂÄÅÇÑÖÔØÜŒÆŠŽČŁĞİ'
const latinWords = 'cote côte coté côté résumé resume naïve naive façade facade Ångström angstrom über uber Zoë Zoe señor senor smörgåsbord straße strasse garçon élève eleve œuvre oeuvre'.split(' ')
const accents = { a: 'á', e: 'é', i: 'í', o: 'ö', u: 'ü', n: 'ñ', c: 'ç' }

const kinds = {
  'names with - _ . : /': [4000, () => many(2, 4, part).map((p, i) => (i ? pick(['-', '_', '.', ':', '/', '_', '-']) : '') + p).join('')],
  'mixed-case names': [2000, () => many(1, 3, part).map((p, i) => (i || below(2) ? capital(p) : p)).join('') + (below(3) ? '' : below(30))],
  'emails and URLs': [2000, () => (below(3) ? `${word()}${pick(['', '.', '_', '+', '-'])}${part()}@${word()}.${pick(['com', 'org', 'co.uk', 'dev'])}` : `https://${word()}.${pick(['com', 'dev'])}/${part()}?${word()}=${part()}`)],
  'numbers, versions, dates': [1500, () => pick([() => String(below(100000)), () => `${below(12)}.${below(30)}.${below(30)}`, () => `v${below(5)}.${below(20)}`, () => `2026-${String(1 + below(12)).padStart(2, '0')}-${String(1 + below(28)).padStart(2, '0')}`, () => `-${below(500)}`, () => `${below(900)},${String(below(1000)).padStart(3, '0')}.${below(100)}`])()],
  'names with symbols $ + < = > | ~ ^ `': [1500, () => many(2, 3, part).map((p, i) => (i ? pick([...'$+<=>|~^`']) : below(3) ? '' : pick([...'$+<=>|~^`'])) + p).join('')],
  'phrases with spaces': [1500, () => many(2, 4, () => (below(3) ? word() : capital(word()))).join(pick([' ', ' ', ', ', '  ', ' & ']))],
  'Latin with accents': [2500, () => (below(3) ? many(2, 8, () => (below(3) ? letters(1, 1) : pick([...latin]))).join('') : pick(latinWords) + (below(2) ? '' : pick(latinWords)))],
  Cyrillic: [1000, () => many(1, 8, () => inRange(0x410, 0x44f)).join('') + (below(5) ? '' : pick(['ё', 'Ё', 'ї', 'є', '-а']))],
  Greek: [1000, () => many(1, 8, () => pick([...'αβγδεζηθικλμνξοπρστυφχψωςάέήίόύώΑΒΓΔΕΖΗΘΛΞΣΦΨΩ'])).join('')],
  'Chinese, Japanese, Korean': [1500, () => pick([() => many(1, 4, () => inRange(0x4e00, 0x9fa5)), () => many(1, 5, () => inRange(0x3041, 0x3093)), () => many(1, 5, () => inRange(0x30a1, 0x30f6)), () => many(1, 4, () => inRange(0xac00, 0xd7a3))])().join('')],
  emoji: [800, () => (below(2) ? word() + pick(['', ' ']) : '') + many(1, 3, () => pick([() => inRange(0x1f600, 0x1f64f), () => inRange(0x1f300, 0x1f5ff), () => '❤️', () => '👩‍💻', () => '👍🏽', () => '🇫🇷'])()).join('')],
  'empty and whitespace': [100, () => (below(12) ? many(1, 5, () => pick([' ', ' ', '\t', '\n', '\u00a0', '\u2003'])).join('') : '')],
}

const seen = new Set()
const add = (kind, string) => !seen.has(string) && seen.add(string) && console.log(JSON.stringify([kind, string]))
for (const [kind, [count, make]] of Object.entries(kinds)) {
  for (let i = 0; i < count; i++) add(kind, make())
}
// Families of strings that differ in one respect only.
for (let i = 0; i < 260; i++) {
  const [a, b] = [letters(2, 5), letters(2, 5)]
  for (const s of [a + b, capital(a) + b, (a + b).toUpperCase(), a + capital(b)]) add('equal except for case', s)
  for (const s of [a + b, `${a}-${b}`, `${a}_${b}`, `${a}.${b}`, `${a} ${b}`, `${a}:${b}`, `-${a}${b}`]) add('equal except for punctuation', s)
  const c = `${pick(['ca', 'ne', 'mu', 'co'])}${a}`
  for (const s of [c, c.replace(/[aeiounc]/, l => accents[l]), c.replace(/[aeiounc](?=[^aeiounc]*$)/, l => accents[l])]) add('equal except for accents', s)
}
