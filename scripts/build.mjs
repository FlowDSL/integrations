#!/usr/bin/env node
// Builds nodes/<slug>.flowdsl-node.json from nodes/src/<slug>.yaml.
//
// FlowDSL node manifests carry each port's JSON Schema inline, so a manifest
// is self-contained for Studio and registries. The packets are written once in
// packets/*.schema.json; this script copies each port's packet in, with every
// reference to packets/_defs.json resolved, and writes x-scopes (the
// permission scopes the node needs, per provider) from scopes.json, which
// `go run ./cmd/release scopes` generates from oauth/providers.go.
//
//   node scripts/build.mjs           write the manifests
//   node scripts/build.mjs --check   fail if a manifest is missing or stale (CI)
import { readFileSync, writeFileSync, readdirSync, existsSync } from 'node:fs'
import { join, dirname, basename } from 'node:path'
import { fileURLToPath } from 'node:url'
import yaml from 'js-yaml'

const root = join(dirname(fileURLToPath(import.meta.url)), '..')
const check = process.argv.includes('--check')
const readJson = p => JSON.parse(readFileSync(join(root, p), 'utf8'))
const defs = readJson('packets/_defs.json')
const scopeTables = readJson('scopes.json').providers

// Profile kinds connected by signing in with a provider: their nodes carry
// x-scopes. Each provider's table in scopes.json lists the kinds it signs in
// for (offered or pending in connect.Providers), e.g. spreadsheet-account on
// Google only. A chat-account or shop-account is linked or keyed, not signed
// in to: its nodes carry x-scopes only on a provider whose own account sends
// (teams-send on microsoft-365), as that provider's table lists them.
const OAUTH_KINDS = new Set(Object.values(scopeTables).flatMap(t => t.kinds))

// x-scopes: provider -> scopes this node needs there (sign-in scopes excluded).
// undefined for a node without any.
function scopesFor(id, kind) {
  const out = {}
  if (!OAUTH_KINDS.has(kind)) {
    for (const provider of Object.keys(scopeTables).sort()) {
      if (scopeTables[provider].nodes[id]) out[provider] = scopeTables[provider].nodes[id]
    }
    return Object.keys(out).length ? out : undefined
  }
  for (const provider of Object.keys(scopeTables).sort()) {
    const s = scopeTables[provider].nodes[id]
    if (!scopeTables[provider].kinds.includes(kind)) {
      if (s) throw new Error(`scopes.json: ${provider} has scopes for ${id}, but doesn't sign in for ${kind}`)
      continue
    }
    if (!s) throw new Error(`scopes.json: ${provider} has no scopes for ${id} (add it to oauth/providers.go)`)
    out[provider] = s
  }
  return out
}

// Resolve "_defs.json#/Name" and "<Packet>.schema.json" references by
// copying the definition in.
function inline(node) {
  if (Array.isArray(node)) return node.map(inline)
  if (!node || typeof node !== 'object') return node
  if (typeof node.$ref === 'string') {
    const { $ref, ...rest } = node
    // Another packet, e.g. "EmailReceived.schema.json": a list of records.
    const p = $ref.match(/^(\w+)\.schema\.json$/)
    if (p) return { ...packet(p[1]), ...inline(rest) }
    const m = $ref.match(/^_defs\.json#\/(\w+)$/)
    if (!m || !defs[m[1]]) throw new Error(`unresolvable $ref ${$ref}`)
    return { ...inline(defs[m[1]]), ...inline(rest) }
  }
  return Object.fromEntries(Object.entries(node).map(([k, v]) => [k, inline(v)]))
}

function packet(name) {
  const file = `packets/${name}.schema.json`
  if (!existsSync(join(root, file))) throw new Error(`no packet ${file}`)
  const { $schema, $id, ...schema } = readJson(file)
  return inline(schema)
}

const AUTHOR = { name: 'FlowDSL', url: 'https://flowdsl.com' }
const REPO = 'https://github.com/flowdsl/integrations'

let stale = 0
for (const f of readdirSync(join(root, 'nodes/src')).filter(f => f.endsWith('.yaml')).sort()) {
  const slug = basename(f, '.yaml')
  const src = yaml.load(readFileSync(join(root, 'nodes/src', f), 'utf8'))
  if (src.id !== `flowdsl/${slug}`) throw new Error(`${f}: id must be flowdsl/${slug}`)
  if (src['x-scopes']) throw new Error(`${f}: x-scopes is generated from oauth/providers.go; remove it here`)
  const port = p => ({ name: p.name, description: p.description, schema: packet(p.name) })
  const { id, name, version, summary, description, kind, language, icon, color, tags, runtime, inputs = [], outputs = [], settingsSchema, published, ...ext } = src
  const manifest = {
    id, name, version, summary, description, kind, language,
    author: AUTHOR, license: 'Apache-2.0', repoUrl: REPO, docsUrl: `${REPO}/blob/main/README.md#nodes`,
    icon, color, tags, runtime,
    inputs: inputs.map(port), outputs: outputs.map(port),
    settingsSchema, published, 'x-scopes': scopesFor(id, settingsSchema?.properties?.account?.['x-profile-kind']), ...ext,
  }
  const out = `nodes/${slug}.flowdsl-node.json`
  const text = `${JSON.stringify(manifest, null, 2)}\n`
  const current = existsSync(join(root, out)) ? readFileSync(join(root, out), 'utf8') : null
  if (current === text) continue
  if (check) { console.error(`stale: ${out} (run npm run build)`); stale++ }
  else { writeFileSync(join(root, out), text); console.log(`wrote ${out}`) }
}
if (stale) process.exit(1)
