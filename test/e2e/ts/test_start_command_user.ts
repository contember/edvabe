/*
 * The start command runs as the user the template sets, as in E2B: the last setUser(), also one of the
 * parent template. Without one it runs as root, as the build steps do. Same environment as
 * test_template_build.ts.
 */

import { test } from 'node:test'
import assert from 'node:assert/strict'

import { Template, Sandbox, waitForFile, type TemplateBuilder } from 'e2b'

const PATH = '/opt/tool/bin:/usr/local/bin:/usr/bin:/bin'
const START = 'echo "$(id -un) $(id -gn) $HOME $PATH" > /tmp/start-user && echo $$ > /tmp/start-pid && exec sleep infinity'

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

// Ubuntu for its PAM setup, which replaces PATH in a login session.
for (const image of ['oven/bun:slim', 'ubuntu:24.04']) {
  test(`the start command runs as the user of the template (${image})`, { timeout: 300_000 }, async t => {
    const name = `edvabe-start-user-${image.replace(/\W/g, '-')}-${Date.now()}`
    const base = () => Template().fromImage(image).setEnvs({ PATH })
    const asUser = { saw: `user user /home/user ${PATH}`, kill: 'stopped' }
    const asRoot = { saw: `root root /root ${PATH}`, kill: 'refused' }

    await t.test('the last setUser()', async () => {
      assert.deepEqual(await startCommandOf(name, base().setUser('root').setUser('user')), asUser)
    })
    await t.test('the user of the parent template', async () => {
      assert.deepEqual(await startCommandOf(`${name}-child`, Template().fromTemplate(name)), asUser)
    })
    await t.test('root when the template asks for it', async () => {
      assert.deepEqual(await startCommandOf(`${name}-root`, base().setUser('root')), asRoot)
    })
    await t.test('root without setUser(), as the build steps', async () => {
      assert.deepEqual(await startCommandOf(`${name}-default`, base()), asRoot)
    })
    await t.test("the template's own HOME", async () => {
      const { saw } = await startCommandOf(`${name}-home`, base().setEnvs({ HOME: '/opt' }).setUser('user'))
      assert.equal(saw, `user user /opt ${PATH}`)
    })
    await t.test('a variable, a numeric id and a group', async () => {
      const template = base().setEnvs({ APP_USER: '1500' }).runCmd('/usr/sbin/useradd -u 1500 -m app', { user: 'root' }).setUser('${APP_USER:-user}:app')
      const { saw } = await startCommandOf(`${name}-variable`, template)
      assert.equal(saw, `app app /home/app ${PATH}`)
    })
    await t.test('an unknown user fails the build', async () => {
      await assert.rejects(Template.build(base().setUser('nobody-here').setStartCmd(START, waitForFile('/tmp/start-pid')), `${name}-unknown`))
    })
  })
}
