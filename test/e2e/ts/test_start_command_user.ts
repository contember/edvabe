/*
 * The start command runs as the template's user, as in E2B: the last setUser(), inherited from the
 * parent template, or `user`. Same environment as test_template_build.ts.
 */

import { test } from 'node:test'
import assert from 'node:assert/strict'

import { Template, Sandbox, waitForFile, type TemplateBuilder } from 'e2b'

const START = 'echo "$(id -un) $HOME $MARKER" > /tmp/start-user && echo $$ > /tmp/start-pid && exec sleep infinity'

/** Builds the template under `name`. Returns what its start command saw and whether the default user can stop it. */
async function startCommandOf(name: string, template: TemplateBuilder) {
  await Template.build(template.setStartCmd(START, waitForFile('/tmp/start-pid')), name)
  const sbx = await Sandbox.create(name, { timeoutMs: 60_000 })
  try {
    const saw = (await sbx.commands.run('cat /tmp/start-user')).stdout.trim()
    const kill = await sbx.commands.run('kill $(cat /tmp/start-pid) && echo stopped || echo refused')
    return { saw, kill: kill.stdout.trim() }
  } finally {
    await sbx.kill()
  }
}

test('the start command runs as the user of the template', { timeout: 300_000 }, async t => {
  const name = `edvabe-start-user-${Date.now()}`
  const base = () => Template().fromImage('oven/bun:slim').setEnvs({ MARKER: 'env-kept' })
  const asUser = { saw: 'user /home/user env-kept', kill: 'stopped' }
  const asRoot = { saw: 'root /root env-kept', kill: 'refused' }

  await t.test('the last setUser()', async () => {
    assert.deepEqual(await startCommandOf(name, base().setUser('root').setUser('user')), asUser)
  })
  await t.test('user by default', async () => {
    assert.deepEqual(await startCommandOf(`${name}-default`, base()), asUser)
  })
  await t.test('root when the template asks for it', async () => {
    assert.deepEqual(await startCommandOf(`${name}-root`, base().setUser('root')), asRoot)
  })
  await t.test('the user of the parent template', async () => {
    assert.deepEqual(await startCommandOf(`${name}-child`, Template().fromTemplate(`${name}-root`)), asRoot)
  })
})
