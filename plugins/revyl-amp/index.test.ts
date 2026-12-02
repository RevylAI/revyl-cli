import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { beforeEach, mock, test } from 'node:test'
import plugin, { devicePoint, imageSize, moduleFromToolSearch, SHIP_NOTE } from './index.ts'
import { devLoopSkillIsStale } from './scripts/sync-skills.mjs'

const PNG_1x1 =
	'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=='
const SESSION = '11111111-2222-4333-8444-555555555555'
const VIEWER = 'https://app.example/sessions/viewer'
const UPLOADED = 'https://amp.example/attachments/screen.png'

type Handler = (...args: any[]) => any

function loadPlugin(
	calls: { name: string; input: Record<string, unknown> }[],
	{ stopped = true, screenshot = PNG_1x1 }: { stopped?: boolean; screenshot?: string } = {},
) {
	const tools: Record<string, any> = {}
	const commands: Record<string, Handler> = {}
	const handlers: Record<string, Handler> = {}
	const skills: string[] = []
	const actions: { def: any; removed: boolean; unsubscribe(): void }[] = []
	const confirms: any[] = []
	const thread = {
		id: 'T-1',
		createQuickAction(def: any) {
			const action = { def, removed: false, unsubscribe: () => (action.removed = true), update() {} }
			actions.push(action)
			return action
		},
		appendUserMessage: async () => {},
	}
	const toolCaller = {
		async call(name: string, input: Record<string, unknown>) {
			calls.push({ name, input })
			if (name === 'tool_search') return { content: [{ type: 'text', text: 'import { start_device_session } from "revyl" // revyl.start_device_session' }] }
			if (name === 'revyl.start_device_session')
				return {
					structuredContent: {
						success: true,
						session_id: input.app_id === 'app-1' ? SESSION : `session-${input.app_id}`,
						platform: input.platform,
						viewer_url: VIEWER,
					},
				}
			if (name === 'revyl.screenshot')
				return { content: [{ type: 'text', text: '{}' }, { type: 'image', data: screenshot, mimeType: 'image/png' }] }
			if (name === 'revyl.stop_device_session')
				return { structuredContent: { session_id: input.session_id, stopped, message: stopped ? 'Stopped.' : 'Stopping.' } }
			throw new Error(`unexpected tool ${name}`)
		},
	}
	const ui = { notify: async () => {}, confirm: async (options: any) => void confirms.push(options) }
	const ctx = { tools: toolCaller, thread, ui, logger: { log() {} }, signal: new AbortController().signal }
	const amp = {
		registerSkill: async ({ path }: { path: string }) => void skills.push(path),
		registerTool: (def: any) => void (tools[def.name] = def),
		registerCommand: (id: string, _options: unknown, handler: Handler) => void (commands[id] = handler),
		on: (event: string, handler: Handler) => void (handlers[event] = handler),
		onDispose: (handler: Handler) => void (handlers.dispose = handler),
		attachments: { upload: async () => ({ url: UPLOADED }) },
		logger: { log() {} },
	}
	return { amp, tools, commands, handlers, skills, actions, confirms, ctx }
}

let calls: { name: string; input: Record<string, unknown> }[]
beforeEach(() => {
	calls = []
	delete process.env.REVYL_AMP_MCP_MODULE
	delete process.env.REVYL_API_KEY
})

test('imageSize reads PNG and JPEG dimensions', () => {
	assert.deepEqual(imageSize(Buffer.from(PNG_1x1, 'base64')), { width: 1, height: 1 })
	const jpeg = Buffer.from([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x04, 0x00, 0x00, 0xff, 0xc0, 0x00, 0x11, 0x08, 0x03, 0x20, 0x01, 0x90, 0x03])
	assert.deepEqual(imageSize(jpeg), { width: 400, height: 800 })
	assert.equal(imageSize(Buffer.from('not an image')), undefined)
})

test('devicePoint scales screenshot pixels to device units', () => {
	assert.deepEqual(devicePoint(300, 600, { width: 600, height: 1200 }, { width: 402, height: 874 }), { x: 201, y: 437 })
})

test('moduleFromToolSearch finds the Revyl MCP module name', () => {
	assert.equal(moduleFromToolSearch({ text: 'revyl_workspace.start_device_session(input)' }), 'revyl_workspace')
	assert.equal(moduleFromToolSearch({ text: 'nothing here' }), undefined)
})

test('starting a device returns its screen and adds Watch live and Stop devices buttons', async () => {
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	const result = await loaded.tools.revyl_start_device.execute({ platform: 'ios', app_id: 'app-1' }, loaded.ctx)

	assert.deepEqual(calls.map((call) => call.name), ['tool_search', 'revyl.start_device_session', 'revyl.screenshot'])
	assert.deepEqual(result[1], { type: 'image', mimeType: 'image/png', url: UPLOADED })
	assert.deepEqual(
		loaded.actions.map((action) => action.def),
		[
			{ text: 'Watch iOS live', icon: 'eye', action: 'open-url', args: { url: VIEWER } },
			{ text: 'Stop devices', action: 'run-command', args: { command: 'stop-devices' } },
		],
	)
})

test('starting a device passes the requested device model and OS version to the hosted server', async () => {
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	const input = { platform: 'android', app_id: 'app-1', device_model: 'Pixel 7', os_version: 'Android 14' }
	await loaded.tools.revyl_start_device.execute(input, loaded.ctx)

	assert.deepEqual(calls.find((call) => call.name === 'revyl.start_device_session')?.input, input)
	assert.ok(loaded.tools.revyl_start_device.inputSchema.properties.device_model)
	assert.ok(loaded.tools.revyl_start_device.inputSchema.properties.os_version)
})

test('each live Watch button of one platform gets its own number, and stopped numbers are reused', async () => {
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	for (const app of ['app-1', 'app-2', 'app-3']) await loaded.tools.revyl_start_device.execute({ platform: 'ios', app_id: app }, loaded.ctx)
	await loaded.tools.revyl_stop_devices.execute({ session_id: SESSION }, loaded.ctx)
	await loaded.tools.revyl_start_device.execute({ platform: 'ios', app_id: 'app-4' }, loaded.ctx)

	const watches = loaded.actions.filter((action) => action.def.icon === 'eye').map((action) => action.def.text)
	assert.deepEqual(watches, ['Watch iOS live', 'Watch iOS 2 live', 'Watch iOS 3 live', 'Watch iOS live'])
})

test('Stop devices stops only the sessions this thread started and removes the buttons', async () => {
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	await loaded.tools.revyl_start_device.execute({ platform: 'android', app_id: 'app-1' }, loaded.ctx)
	await loaded.commands['stop-devices'](loaded.ctx)

	assert.deepEqual(calls.at(-1), { name: 'revyl.stop_device_session', input: { session_id: SESSION } })
	assert.ok(loaded.actions.every((action) => action.removed))
	await assert.rejects(loaded.tools.revyl_screenshot.execute({}, loaded.ctx), /No Revyl device is live/)
	await loaded.commands['before-after'](loaded.ctx)
	assert.deepEqual(loaded.confirms[0].fields.map((field: any) => field.label), ['Android before', 'Android after'])
})

test('unloading the plugin stops the devices it started', async () => {
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	await loaded.tools.revyl_start_device.execute({ platform: 'ios', app_id: 'app-1' }, loaded.ctx)
	await loaded.handlers.dispose()

	assert.deepEqual(calls.at(-1), { name: 'revyl.stop_device_session', input: { session_id: SESSION } })
})

test('a device still stopping stays tracked with its Stop devices button', async () => {
	const loaded = loadPlugin(calls, { stopped: false })
	await plugin(loaded.amp as any)
	await loaded.tools.revyl_start_device.execute({ platform: 'android', app_id: 'app-1' }, loaded.ctx)
	const result = await loaded.tools.revyl_stop_devices.execute({}, loaded.ctx)

	assert.match(result, /still tracked/)
	assert.ok(loaded.actions.every((action) => !action.removed))
	await loaded.tools.revyl_screenshot.execute({}, loaded.ctx)
})

test('an edit while a device is live returns the result with a fresh screen link', async (t) => {
	t.mock.timers.enable({ apis: ['setTimeout', 'Date'] })
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	const event = { thread: { id: 'T-1' }, tool: 'edit_file', status: 'done', input: {}, output: 'Edited App.tsx' }

	assert.equal(await loaded.handlers['tool.result'](event, loaded.ctx), undefined)
	await loaded.tools.revyl_start_device.execute({ platform: 'ios', app_id: 'app-1' }, loaded.ctx)
	t.mock.timers.tick(60_000)
	const pending = loaded.handlers['tool.result'](event, loaded.ctx)
	t.mock.timers.tick(2_000)
	const replaced = await pending

	assert.equal(replaced.status, 'done')
	assert.match(replaced.output, /^Edited App\.tsx\n\nRevyl iOS screen after this edit/)
	assert.ok(replaced.output.includes(UPLOADED))
	assert.equal(await loaded.handlers['tool.result']({ ...event, tool: 'Read' }, loaded.ctx), undefined)
})

test('Ship appends the Revyl verification note with captured screens; Push to Branch does not', async () => {
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	assert.deepEqual(loaded.handlers['changes.prompt']({ thread: { id: 'T-1' }, workflow: 'ship' }), { append: SHIP_NOTE })
	assert.equal(loaded.handlers['changes.prompt']({ thread: { id: 'T-1' }, workflow: 'push_branch' }), undefined)
})

test('a raw tap goes to the session device proxy with the API key and scaled point', async (t) => {
	process.env.REVYL_API_KEY = 'test-key'
	process.env.REVYL_AMP_MCP_MODULE = 'revyl'
	const requests: { url: string; init: RequestInit }[] = []
	t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
		requests.push({ url, init })
		const body = url.endsWith(`/device-sessions/${SESSION}`)
			? { workflow_run_id: 'run-1', screen_width: 2, screen_height: 2 }
			: { success: true }
		return new Response(JSON.stringify(body), { status: 200 })
	})
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	await loaded.tools.revyl_start_device.execute({ platform: 'ios', app_id: 'app-1' }, loaded.ctx)
	await loaded.tools.revyl_tap.execute({ x: 1, y: 1 }, loaded.ctx)

	assert.equal(requests[1].url, 'https://backend.revyl.ai/api/v1/execution/device-proxy/run-1/tap')
	assert.deepEqual(JSON.parse(String(requests[1].init.body)), { x: 2, y: 2 })
	assert.equal((requests[1].init.headers as Record<string, string>).Authorization, 'Bearer test-key')
})

test('a raw tap on a session the thread did not start keeps the scale of its last screenshot', async (t) => {
	process.env.REVYL_API_KEY = 'test-key'
	process.env.REVYL_AMP_MCP_MODULE = 'revyl'
	const bodies: unknown[] = []
	t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
		if (init.body) bodies.push(JSON.parse(String(init.body)))
		const body = url.endsWith('/device-sessions/other') ? { workflow_run_id: 'run-2', screen_width: 3, screen_height: 3 } : { success: true }
		return new Response(JSON.stringify(body), { status: 200 })
	})
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	await loaded.tools.revyl_screenshot.execute({ session_id: 'other' }, loaded.ctx)
	await loaded.tools.revyl_tap.execute({ session_id: 'other', x: 1, y: 1 }, loaded.ctx)

	assert.deepEqual(bodies, [{ x: 3, y: 3 }])
})

for (const { scenario, screenshot, session, error } of [
	{ scenario: 'the screenshot size is unreadable', screenshot: Buffer.from('not an image').toString('base64'), session: { workflow_run_id: 'run-1', screen_width: 2, screen_height: 2 }, error: /readable screenshot/ },
	{ scenario: 'Revyl has not reported the device size', screenshot: PNG_1x1, session: { workflow_run_id: 'run-1' }, error: /screen size yet/ },
]) {
	test(`a raw tap is refused when ${scenario}`, async (t) => {
		process.env.REVYL_API_KEY = 'test-key'
		process.env.REVYL_AMP_MCP_MODULE = 'revyl'
		const posts: string[] = []
		t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
			if (init.method === 'POST') posts.push(url)
			return new Response(JSON.stringify(init.method === 'GET' ? session : { success: true }), { status: 200 })
		})
		const loaded = loadPlugin(calls, { screenshot })
		await plugin(loaded.amp as any)
		await loaded.tools.revyl_start_device.execute({ platform: 'ios', app_id: 'app-1' }, loaded.ctx)

		await assert.rejects(loaded.tools.revyl_tap.execute({ x: 1, y: 1 }, loaded.ctx), error)
		assert.deepEqual(posts, [])
	})
}

test('bundled skills are registered, fresh, and list every plugin tool', async () => {
	const loaded = loadPlugin(calls)
	await plugin(loaded.amp as any)
	assert.deepEqual(loaded.skills, ['skills/revyl-device-loop', 'skills/revyl-cli-dev-loop'])
	assert.equal(devLoopSkillIsStale(), false)
	const skill = readFileSync(new URL('./skills/revyl-device-loop/SKILL.md', import.meta.url), 'utf8')
	const listed = [...skill.split('\n---')[0].matchAll(/^  - (\S+)$/gm)].map((match) => match[1])
	assert.deepEqual(listed.sort(), Object.keys(loaded.tools).sort())
})
