// The child-process side of a JavaScript client: one JSON line in, one JSON line out.
import { readFileSync } from 'node:fs'
import { readdir, readFile } from 'node:fs/promises'
import { createInterface } from 'node:readline'

export async function serve(operations, refusal) {
  for await (const line of createInterface({ input: process.stdin })) {
    const { op, ...values } = JSON.parse(line)
    let answer
    try {
      answer = { ok: (await operations[op](values)) ?? {} }
    } catch (error) {
      answer = { error: { ...refusal(error), message: String(error.message ?? error) } }
    }
    process.stdout.write(`${JSON.stringify(answer)}\n`)
  }
}

/** Calls put for every file of the folder, eight at a time. */
export async function putFolder({ bucket, prefix, folder }, put) {
  const files = await readdir(folder)
  const work = async () => {
    for (let name = files.pop(); name; name = files.pop()) {
      await put({ bucket, key: prefix + name, body: await readFile(`${folder}/${name}`) })
    }
  }
  await Promise.all(Array.from({ length: 8 }, work))
}

export const version = (name) => ({ version: `${name} ${JSON.parse(readFileSync(`node_modules/${name}/package.json`)).version}` })
