#!/usr/bin/env node
// Validates every nodes/*.flowdsl-node.json against the FlowDSL node manifest
// schema, then applies this repo's rules.
//
//   node scripts/validate.mjs [path/to/flowdsl-node.schema.json]
//
// The schema path defaults to $FLOWDSL_SPEC/schemas/flowdsl-node.schema.json,
// then ../spec/schemas/flowdsl-node.schema.json (a flowdsl/spec checkout next
// to this repo, as in ~/Projects/flowdsl). CI checks flowdsl/spec out there.
import { readFileSync, readdirSync, existsSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import Ajv from 'ajv'
import addFormats from 'ajv-formats'

const root = join(dirname(fileURLToPath(import.meta.url)), '..')
const candidates = [
  process.argv[2],
  process.env.FLOWDSL_SPEC && join(process.env.FLOWDSL_SPEC, 'schemas/flowdsl-node.schema.json'),
  join(root, '../spec/schemas/flowdsl-node.schema.json'),
].filter(Boolean)
const schemaPath = candidates.find(p => existsSync(p))
if (!schemaPath) { console.error(`flowdsl-node.schema.json not found (tried ${candidates.join(', ')})`); process.exit(2) }

// The published schema has a trailing comma (flowdsl/spec issue, gap G1).
// Tolerate it here until it is fixed upstream.
const schema = JSON.parse(readFileSync(schemaPath, 'utf8').replace(/,(\s*[}\]])/g, '$1'))
const ajv = new Ajv({ allErrors: true, strict: false })
addFormats(ajv)
const validate = ajv.compile(schema)

const PASCAL = /^[A-Z][A-Za-z0-9]*$/
const CAMEL = /^[a-z][A-Za-z0-9]*$/
const SECRETISH = /(password|secret|token|apikey)/i
const PROFILE_KINDS = new Set(readdirSync(join(root, 'profiles')).map(f => f.replace('.schema.json', '')))

let failures = 0
const fail = (file, msg) => { console.error(`✗ ${file}: ${msg}`); failures++ }

const files = readdirSync(join(root, 'nodes')).filter(f => f.endsWith('.flowdsl-node.json')).sort()
for (const f of files) {
  const m = JSON.parse(readFileSync(join(root, 'nodes', f), 'utf8'))
  if (!validate(m)) for (const e of validate.errors) fail(f, `schema ${e.instancePath || '/'} ${e.message}`)

  // Repo rules
  if (`${m.id.split('/')[1]}.flowdsl-node.json` !== f) fail(f, `file name must match id ${m.id}`)
  if (m.license !== 'Apache-2.0') fail(f, 'license must be Apache-2.0')
  for (const p of [...(m.inputs || []), ...(m.outputs || [])]) {
    if (!PASCAL.test(p.name)) fail(f, `port ${p.name} must be PascalCase (a packet name)`)
    if (!p.schema) fail(f, `port ${p.name} has no schema`)
  }
  const props = m.settingsSchema?.properties || {}
  const account = props.account
  if (!account) fail(f, 'settingsSchema needs an account property')
  else if (!PROFILE_KINDS.has(account['x-profile-kind'])) fail(f, `account x-profile-kind must be one of ${[...PROFILE_KINDS].join(', ')}`)
  for (const [k, v] of Object.entries(props)) {
    if (!CAMEL.test(k)) fail(f, `setting ${k} must be camelCase`)
    // Credentials belong in the account profile, never in node settings.
    if (SECRETISH.test(k) || v.format === 'password' || v['x-ui']?.secret) fail(f, `setting ${k} looks like a credential; put it in the profile`)
  }
  // Nodes that send in the owner's name must require an approval on input.
  const sends = (m.tags || []).includes('approval')
  for (const p of m.inputs || []) {
    const needsApproval = p.schema?.properties?.approval && p.schema.required?.includes('approval')
    if (sends && !needsApproval) fail(f, `input ${p.name} must require approval (node is tagged approval)`)
  }
}

console.log(failures ? `${failures} problem(s) in ${files.length} manifests` : `✓ ${files.length} manifests valid against ${schemaPath.replace(`${root}/`, '')}`)
process.exit(failures ? 1 : 0)
