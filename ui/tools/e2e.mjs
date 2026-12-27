// Runs the browser tests against servers it starts itself, so nothing has to
// be running but PostgreSQL and no port or database is shared with another
// checkout. Each shard gets its own server, database and storage directory.
//
//   just test-e2e-frontend                            every spec, split across servers
//   just test-e2e-frontend e2e/files.spec.ts -g move  Playwright arguments, one server

import { availableParallelism, tmpdir } from 'node:os'
import { mkdtemp, rm } from 'node:fs/promises'
import { createServer } from 'node:net'
import { join } from 'node:path'
import { SQL } from 'bun'

const ui = join(import.meta.dir, '..')
const root = join(ui, '..')
const args = process.argv.slice(2)
const shards = args.length ? 1 : Number(process.env.SHARDS) || Math.min(4, Math.ceil(availableParallelism() / 2))
const base = new URL(process.env.TEST_DATABASE_URL || 'postgres://filemonk:devpassword@localhost:5432/filemonk?sslmode=disable')
const password = 'devpass123'

const work = await mkdtemp(join(tmpdir(), 'filemonk-e2e-'))
const binary = join(work, 'server')
const admin = new SQL(databaseURL('postgres'), { max: 1 })
const servers = []
const databases = []

function databaseURL(name) {
  const url = new URL(base)
  url.pathname = `/${name}`
  return url.href
}

async function run(cmd, options = {}) {
  const proc = Bun.spawn(cmd, { cwd: ui, stdout: 'pipe', stderr: 'pipe', ...options })
  const [out, err, code] = await Promise.all([new Response(proc.stdout).text(), new Response(proc.stderr).text(), proc.exited])
  if (code) throw new Error(`${cmd.join(' ')} failed:\n${out}${err}`)
}

function freePort() {
  return new Promise((resolve, reject) => {
    const probe = createServer().on('error', reject).listen(0, '127.0.0.1', () => {
      const { port } = probe.address()
      probe.close(() => resolve(port))
    })
  })
}

async function startServer(index) {
  const database = `filemonk_e2e_${process.pid}_${index}`
  await admin.unsafe(`CREATE DATABASE ${database}`)
  databases.push(database)
  // These databases are thrown away, so commits need not wait for the disk.
  await admin.unsafe(`ALTER DATABASE ${database} SET synchronous_commit = off`)

  const port = await freePort()
  const url = `http://localhost:${port}`
  // Settings for another server in the caller's shell must not leak in.
  const shell = Object.entries(process.env).filter(([name]) => !name.startsWith('FILEMONK_'))
  const env = {
    ...Object.fromEntries(shell),
    FILEMONK_DATABASE__URL: databaseURL(database),
    FILEMONK_SERVER__HOST: '127.0.0.1',
    FILEMONK_SERVER__PORT: String(port),
    FILEMONK_SERVER__BASE_URL: url,
    FILEMONK_AUTH__JWT_SECRET: crypto.randomUUID() + crypto.randomUUID(),
    FILEMONK_SETTINGS__ENCRYPTION_KEY: Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString('base64'),
    FILEMONK_WEBHOOKS__ENABLED: 'true',
    FILEMONK_STORAGE__DEFAULT_BACKEND: 'local',
    FILEMONK_STORAGE__LOCAL__ROOT_DIR: join(work, `files-${index}`),
  }
  const account = { cwd: root, env: { ...env, FILEMONK_ADMIN_PASSWORD: password } }
  await run([binary, '-migrate'], account)
  await run([binary, '-create-admin', 'alex@example.com', '-admin-name', 'Alex Morgan'], account)
  await run([binary, '-create-admin', 'sam@example.com', '-admin-name', 'Sam Carter', '-admin=false'], account)

  const log = join(work, `server-${index}.log`)
  const proc = Bun.spawn([binary], { cwd: root, env, stdout: Bun.file(log), stderr: Bun.file(log) })
  servers.push(proc)
  const deadline = Date.now() + 30_000
  while (true) {
    if (await fetch(`${url}/health/ready`).then((r) => r.ok, () => false)) return { url, database, log }
    if (proc.exitCode !== null || Date.now() > deadline) throw new Error(`The server did not start:\n${await Bun.file(log).text()}`)
    await Bun.sleep(50)
  }
}

async function test(index) {
  const { url, database, log } = await startServer(index)
  const split = shards > 1 ? [`--shard=${index}/${shards}`, '--reporter=list', '--retries=1'] : args
  const proc = Bun.spawn(['bun', 'run', 'test:e2e', ...split, `--output=test-results/${index}`], {
    cwd: ui,
    env: {
      ...process.env,
      FILEMONK_URL: url,
      FILEMONK_TEST_EMAIL: 'alex@example.com',
      FILEMONK_TEST_DATABASE_URL: databaseURL(database),
      PLAYWRIGHT_HTML_OPEN: 'never',
      PLAYWRIGHT_CHROMIUM_PATH: process.env.PLAYWRIGHT_CHROMIUM_PATH || Bun.which('chromium') || '',
    },
    stdout: shards > 1 ? 'pipe' : 'inherit',
    stderr: shards > 1 ? 'pipe' : 'inherit',
  })
  const output = shards > 1 ? await Promise.all([new Response(proc.stdout).text(), new Response(proc.stderr).text()]) : []
  const code = await proc.exited
  if (output.length) console.log(output.join('').trimEnd())
  if (code) console.log(`\nLast lines of the server log:\n${(await Bun.file(log).text()).split('\n').slice(-20).join('\n')}`)
  return code
}

async function cleanUp() {
  for (const proc of servers) proc.kill()
  await Promise.all(servers.map((proc) => proc.exited))
  for (const name of databases) await admin.unsafe(`DROP DATABASE IF EXISTS ${name} WITH (FORCE)`)
  await admin.end()
  await rm(work, { recursive: true, force: true })
}

for (const signal of ['SIGINT', 'SIGTERM']) process.on(signal, () => cleanUp().finally(() => process.exit(130)))

let code = 1
try {
  await admin`SELECT 1`.catch((error) => {
    throw new Error(`No PostgreSQL at ${base.host}: run 'just db-up' or set TEST_DATABASE_URL (${error.message})`)
  })
  await run(['bun', 'install', '--frozen-lockfile'])
  await Promise.all([run(['bun', 'run', 'build']), run(['go', 'build', '-o', binary, './cmd/server'], { cwd: root })])
  const codes = await Promise.all(Array.from({ length: shards }, (_, i) => test(i + 1)))
  code = codes.every((c) => c === 0) ? 0 : 1
} catch (error) {
  console.error(error.message)
} finally {
  await cleanUp()
}
process.exit(code)
