import type {
	PluginAPI,
	PluginThread,
	PluginToolResultContentBlock,
	PluginUI,
	QuickAction,
} from '@ampcode/plugin'
import { setTimeout as sleep } from 'node:timers/promises'

const API_URL = (process.env.REVYL_API_URL ?? 'https://backend.revyl.ai').replace(/\/+$/, '')
const API_TIMEOUT_MS = 60_000
const MAC_READY_TIMEOUT_MS = 120_000
const EDIT_TOOLS = new Set(['edit_file', 'create_file', 'apply_patch'])
const EDIT_SCREENSHOT_INTERVAL_MS = 15_000
const EDIT_SETTLE_MS = 2_000
const STOP_COMMAND = 'stop-devices'
const MCP_HINT =
	"Connect Revyl's hosted MCP server to the Amp CLI first: amp mcp add revyl https://backend.revyl.ai/api/v1/mcp, then amp mcp doctor to sign in."
export const SHIP_NOTE =
	'Before shipping, verify the change on a Revyl cloud device and put before and after screenshots of the app in the pull request description.'

export type McpContent = { type: string; text?: string; data?: string; mimeType?: string }
export type McpResult = { content?: McpContent[]; structuredContent?: Record<string, unknown> }
type Tools = { call(name: string, input: Record<string, unknown>): Promise<unknown> }
type Size = { width: number; height: number }

export interface Screen {
	mimeType: string
	data: string
	url?: string
	size?: Size
}

interface Device {
	sessionId: string
	platform: string
	viewerUrl?: string
	watch?: QuickAction
	watchNumber?: number
	first?: Screen
	last?: Screen
	workflowRunId?: string
	deviceSize?: Size
}

interface ThreadDevices {
	devices: Map<string, Device>
	otherDevices: Map<string, Device>
	ended: Device[]
	tools?: Tools
	stop?: QuickAction
	lastEditScreenshotAt: number
}

export function imageSize(bytes: Uint8Array): Size | undefined {
	const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
	if (bytes.length >= 24 && view.getUint32(0) === 0x89504e47) {
		return { width: view.getUint32(16), height: view.getUint32(20) }
	}
	if (bytes.length < 4 || view.getUint16(0) !== 0xffd8) return undefined
	let offset = 2
	while (offset + 9 < bytes.length && bytes[offset] === 0xff) {
		const marker = bytes[offset + 1]
		if (marker >= 0xc0 && marker <= 0xcf && marker !== 0xc4 && marker !== 0xc8 && marker !== 0xcc) {
			return { width: view.getUint16(offset + 7), height: view.getUint16(offset + 5) }
		}
		offset += 2 + view.getUint16(offset + 2)
	}
	return undefined
}

export function devicePoint(x: number, y: number, screen: Size, device: Size) {
	return {
		x: Math.round((x * device.width) / screen.width),
		y: Math.round((y * device.height) / screen.height),
	}
}

export function structuredResult(result: McpResult): Record<string, unknown> {
	if (result.structuredContent) return result.structuredContent
	const text = result.content?.find((block) => block.type === 'text')?.text
	return text ? JSON.parse(text) : {}
}

export function platformLabel(platform: string): string {
	return { ios: 'iOS', android: 'Android', web: 'browser', macos: 'Mac' }[platform] ?? platform
}

export function shipNote(screens: { before?: Screen; after?: Screen }[]): string {
	const links = screens.flatMap(({ before, after }) =>
		before?.url && after?.url && before.url !== after.url ? [`before ${before.url}, after ${after.url}`] : [],
	)
	return links.length === 0
		? SHIP_NOTE
		: `${SHIP_NOTE} Screens this thread captured on Revyl: ${links.join('; ')}.`
}

export function moduleFromToolSearch(result: unknown): string | undefined {
	return /([A-Za-z0-9_-]+)\.start_device_session\b/.exec(JSON.stringify(result))?.[1]
}

export default async function (amp: PluginAPI) {
	await amp.registerSkill({ path: 'skills/revyl-device-loop' })
	await amp.registerSkill({ path: 'skills/revyl-cli-dev-loop' })
	const threads = new Map<string, ThreadDevices>()
	let mcpModule = process.env.REVYL_AMP_MCP_MODULE
	let apiKey = process.env.REVYL_API_KEY

	const stateFor = (threadID: string): ThreadDevices => {
		let state = threads.get(threadID)
		if (!state) {
			state = { devices: new Map(), otherDevices: new Map(), ended: [], lastEditScreenshotAt: 0 }
			threads.set(threadID, state)
		}
		return state
	}

	async function callRevyl(tools: Tools, name: string, input: Record<string, unknown>): Promise<McpResult> {
		mcpModule ??= moduleFromToolSearch(await tools.call('tool_search', { query: 'revyl start_device_session' }).catch(() => undefined))
		try {
			return (await tools.call(mcpModule ? `${mcpModule}.${name}` : `mcp__revyl__${name}`, input)) as McpResult
		} catch (error) {
			if (mcpModule || !/unknown|not found|no such tool/i.test(String(error))) throw error
			throw new Error(`Revyl's MCP tools are not available in this thread. ${MCP_HINT}`)
		}
	}

	async function capture(tools: Tools, device: Device): Promise<Screen> {
		const result = await callRevyl(tools, 'screenshot', { session_id: device.sessionId })
		const image = result.content?.find((block) => block.type === 'image' && block.data)
		if (!image?.data) {
			throw new Error(result.content?.find((block) => block.type === 'text')?.text ?? 'Revyl returned no screen.')
		}
		const mimeType = image.mimeType ?? 'image/jpeg'
		const screen: Screen = { mimeType, data: image.data, size: imageSize(Buffer.from(image.data, 'base64')) }
		try {
			screen.url = (await amp.attachments.upload({ data: image.data, mimeType })).url
		} catch (error) {
			amp.logger.log(`Screenshot upload failed, returning it inline: ${error}`)
		}
		device.first ??= screen
		device.last = screen
		return screen
	}

	// A Mac session starts before its screen does, so its first screenshot and
	// action fail until the desktop is ready.
	async function captureWhenReady(tools: Tools, device: Device, signal: AbortSignal): Promise<Screen> {
		const deadline = Date.now() + MAC_READY_TIMEOUT_MS
		for (let waitMs = 500; ; waitMs = Math.min(waitMs * 2, 2_000)) {
			try {
				return await capture(tools, device)
			} catch (error) {
				if (device.platform !== 'macos' || device.last || Date.now() + waitMs > deadline) throw error
				await sleep(waitMs, undefined, { signal })
			}
		}
	}

	const screenedDevices = (state: ThreadDevices): Device[] => [...state.devices.values(), ...state.ended]

	const imageBlock = (screen: Screen): PluginToolResultContentBlock =>
		screen.url
			? { type: 'image', mimeType: screen.mimeType, url: screen.url }
			: { type: 'image', mimeType: screen.mimeType, data: screen.data }

	const pointTools: Record<string, string> = { ios: 'revyl_tap, revyl_type and revyl_swipe take', android: 'revyl_tap, revyl_type and revyl_swipe take', macos: 'revyl_computer_action takes' }
	const withScreen = (text: string, screen: Screen, platform: string): PluginToolResultContentBlock[] => [
		{
			type: 'text',
			text: !pointTools[platform]
				? text
				: screen.size
					? `${text}\nScreen is ${screen.size.width}x${screen.size.height} pixels; ${pointTools[platform]} points in these pixels.`
					: `${text}\nThis screenshot's size is unreadable, so actions at a point wait for the next screenshot.`,
		},
		imageBlock(screen),
	]

	function pickDevice(state: ThreadDevices, sessionID: unknown): Device {
		if (typeof sessionID === 'string' && sessionID) {
			const known = state.devices.get(sessionID) ?? state.otherDevices.get(sessionID)
			if (known) return known
			const device: Device = { sessionId: sessionID, platform: 'unknown' }
			state.otherDevices.set(sessionID, device)
			return device
		}
		const devices = [...state.devices.values()]
		if (devices.length === 1) return devices[0]
		throw new Error(
			devices.length === 0
				? 'No Revyl device is live in this thread. Start one with revyl_start_device.'
				: `Several devices are live; pass session_id, one of ${devices.map((d) => `${d.sessionId} (${platformLabel(d.platform)})`).join(', ')}.`,
		)
	}

	function refreshQuickActions(thread: PluginThread, state: ThreadDevices) {
		for (const device of state.devices.values()) {
			if (device.watch || !device.viewerUrl) continue
			const taken = new Set(
				[...state.devices.values()].filter((d) => d.watch && d.platform === device.platform).map((d) => d.watchNumber),
			)
			let n = 1
			while (taken.has(n)) n++
			device.watchNumber = n
			device.watch = thread.createQuickAction({
				text: `Watch ${platformLabel(device.platform)}${n > 1 ? ` ${n}` : ''} live`,
				icon: 'eye',
				action: 'open-url',
				args: { url: device.viewerUrl },
			})
		}
		if (state.devices.size > 0) {
			state.stop ??= thread.createQuickAction({
				text: 'Stop devices',
				action: 'run-command',
				args: { command: STOP_COMMAND },
			})
		} else {
			state.stop?.unsubscribe()
			state.stop = undefined
		}
	}

	async function stopDevices(tools: Tools, thread: PluginThread, sessionID?: string): Promise<string[]> {
		const state = stateFor(thread.id)
		const targets = sessionID ? [pickDevice(state, sessionID)] : [...state.devices.values()]
		const lines: string[] = []
		for (const device of targets) {
			try {
				const stopped = structuredResult(await callRevyl(tools, 'stop_device_session', { session_id: device.sessionId }))
				if (stopped.stopped !== true) {
					lines.push(`${device.sessionId}: ${stopped.message ?? 'still stopping'}; still tracked until a stop confirms it.`)
					continue
				}
				lines.push(`${device.sessionId}: ${stopped.message ?? 'stopped'}`)
				device.watch?.unsubscribe()
				device.watch = undefined
				state.devices.delete(device.sessionId)
				state.otherDevices.delete(device.sessionId)
				state.ended.push(device)
			} catch (error) {
				lines.push(`${device.sessionId}: not stopped (${error instanceof Error ? error.message : error})`)
			}
		}
		refreshQuickActions(thread, state)
		return lines
	}

	async function revylApiKey(ui: PluginUI): Promise<string> {
		if (apiKey) return apiKey
		const entered = await ui.input({
			title: 'Revyl API key',
			helpText:
				"Raw taps, typing and swipes call Revyl's API, which needs an API key for the organization your Revyl MCP connection uses. Amp keeps it in memory until the plugin reloads; set REVYL_API_KEY to skip this prompt.",
			secret: true,
			fieldName: 'REVYL_API_KEY',
			submitButtonText: 'Use key',
		})
		if (!entered?.trim()) throw new Error('Raw device input needs a Revyl API key: set REVYL_API_KEY or enter one when asked.')
		apiKey = entered.trim()
		return apiKey
	}

	async function revylApi(key: string, method: string, path: string, body?: unknown, signal?: AbortSignal) {
		const response = await fetch(API_URL + path, {
			method,
			headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
			body: body === undefined ? undefined : JSON.stringify(body),
			signal: AbortSignal.any([AbortSignal.timeout(API_TIMEOUT_MS), ...(signal ? [signal] : [])]),
		})
		const text = await response.text()
		if (!response.ok) {
			throw new Error(`Revyl API returned ${response.status} for ${method} ${path.split('/').slice(0, 5).join('/')}: ${text.slice(0, 300)}`)
		}
		return text ? (JSON.parse(text) as Record<string, unknown>) : {}
	}

	async function deviceInput(
		ctx: { ui: PluginUI; tools: Tools; thread: PluginThread; signal: AbortSignal },
		input: Record<string, unknown>,
		action: 'tap' | 'swipe' | 'input',
		body: (point: { x: number; y: number }, platform: string) => Record<string, unknown>,
	): Promise<PluginToolResultContentBlock[]> {
		const device = pickDevice(stateFor(ctx.thread.id), input.session_id)
		if (device.platform === 'web' || device.platform === 'macos') {
			throw new Error(
				`Raw taps, typing and swipes work on iOS and Android. Act on this ${platformLabel(device.platform)} with ${device.platform === 'macos' ? 'revyl_computer_action' : 'revyl_device_instruction'}.`,
			)
		}
		const screen = device.last?.size
		if (!screen) throw new Error('Take a readable screenshot of this session first; raw input takes points in its pixels.')
		const key = await revylApiKey(ctx.ui)
		if (!device.workflowRunId || !device.deviceSize) {
			const detail = await revylApi(key, 'GET', `/api/v1/execution/device-sessions/${device.sessionId}`, undefined, ctx.signal)
			if (typeof detail.workflow_run_id !== 'string') {
				throw new Error('That session is not running yet. Take a screenshot to wait for it, then try again.')
			}
			device.workflowRunId = detail.workflow_run_id
			if (device.platform === 'unknown' && typeof detail.platform === 'string') device.platform = detail.platform
			if (typeof detail.screen_width === 'number' && typeof detail.screen_height === 'number') {
				device.deviceSize = { width: detail.screen_width, height: detail.screen_height }
			}
		}
		if (!device.deviceSize) {
			throw new Error("Revyl has not reported this device's screen size yet, so the point cannot be placed. Use revyl_device_instruction, or try again shortly.")
		}
		const point = devicePoint(Number(input.x), Number(input.y), screen, device.deviceSize)
		const result = await revylApi(
			key,
			'POST',
			`/api/v1/execution/device-proxy/${device.workflowRunId}/${action}`,
			body(point, device.platform),
			ctx.signal,
		)
		if (result.success === false) throw new Error(String(result.error ?? `${action} failed`))
		return withScreen(`Sent ${action} at device point (${point.x}, ${point.y}) on ${device.sessionId}.`, await capture(ctx.tools, device), device.platform)
	}

	const sessionIdProperty = {
		type: 'string',
		description: 'session_id from revyl_start_device. Optional when exactly one device is live in this thread.',
	}
	const pointProperties = {
		x: { type: 'number', description: 'X in the pixels of the latest screenshot of this session.' },
		y: { type: 'number', description: 'Y in the pixels of the latest screenshot of this session.' },
	}

	amp.registerTool({
		name: 'revyl_start_device',
		title: 'Start Revyl device',
		transcriptGroup: { active: 'Starting Revyl device', complete: 'Started Revyl device' },
		description:
			"Start a Revyl cloud session, wait until it boots, and return its first screen as an image: an iOS or Android device with an app installed, a web browser on a Web app (platform web, app_id required), or a Mac computer (platform macos, no app). A Mac started with persistent keeps its disk when it stops, and computer_id or computer_name starts a stopped persistent Mac again; find them with Revyl's list_persistent_computers tool. Uses the organization's device time until stopped, so call it only when the user asks for a device. Find app_id with Revyl's list_apps tool. Adds Watch live and Stop devices buttons to the thread.",
		inputSchema: {
			type: 'object',
			properties: {
				platform: { type: 'string', enum: ['ios', 'android', 'web', 'macos'] },
				app_id: { type: 'string', description: "ios, android, web: the app's ID from list_apps; installs or opens its default build. Required for web." },
				build_id: { type: 'string', description: 'One exact build ID instead of the default build.' },
				branch: { type: 'string', description: "Use this branch's newest completed build." },
				device_model: { type: 'string', description: 'Device to start instead of the default, such as "iPhone 16" or "Pixel 7".' },
				os_version: { type: 'string', description: 'OS version for device_model, such as "iOS 18.5". Defaults to the newest that model supports.' },
				persistent: { type: 'boolean', description: 'macos: create a persistent Mac whose disk is saved when it stops.' },
				from_snapshot: { type: 'string', description: 'macos: create a persistent Mac from this snapshot ID or name (list_computer_snapshots).' },
				name: { type: 'string', description: 'macos: a name for a new persistent Mac.' },
				computer_id: { type: 'string', description: 'macos: start this stopped persistent Mac again.' },
				computer_name: { type: 'string', description: 'macos: start the stopped persistent Mac with this name again.' },
				intent: { type: 'string', description: 'What the device is for, in a few plain words. No secrets or code.' },
			},
			required: ['platform'],
		},
		async execute(input, ctx) {
			const started = structuredResult(await callRevyl(ctx.tools, 'start_device_session', input))
			if (typeof started.session_id !== 'string') throw new Error(JSON.stringify(started))
			const device: Device = {
				sessionId: started.session_id,
				platform: String(started.platform ?? input.platform),
				viewerUrl: [started.viewer_url, started.computer_url].find((url): url is string => typeof url === 'string'),
			}
			const state = stateFor(ctx.thread.id)
			state.tools = ctx.tools
			state.devices.set(device.sessionId, device)
			refreshQuickActions(ctx.thread, state)
			const summary = JSON.stringify(started)
			try {
				return withScreen(`Started: ${summary}`, await captureWhenReady(ctx.tools, device, ctx.signal), device.platform)
			} catch (error) {
				return `Started: ${summary}\nThe first screenshot failed (${error instanceof Error ? error.message : error}); call revyl_screenshot to wait for the device.`
			}
		},
	})

	amp.registerTool({
		name: 'revyl_screenshot',
		title: 'Revyl screenshot',
		transcriptGroup: { active: 'Looking at Revyl device', complete: 'Looked at Revyl device' },
		description: 'Return the current screen of a Revyl device session as an image. Waits for a device that is still booting.',
		inputSchema: { type: 'object', properties: { session_id: sessionIdProperty } },
		async execute(input, ctx) {
			const device = pickDevice(stateFor(ctx.thread.id), input.session_id)
			return withScreen(`Screen of ${device.sessionId}.`, await captureWhenReady(ctx.tools, device, ctx.signal), device.platform)
		},
	})

	for (const [tool, mcpTool, verb] of [
		['revyl_device_instruction', 'device_instruction', 'Do one step on the app'],
		['revyl_device_validation', 'device_validation', 'Check the screen'],
	] as const) {
		amp.registerTool({
			name: tool,
			title: verb,
			transcriptGroup: { active: `${verb} on Revyl`, complete: `${verb} on Revyl` },
			description: `${verb} of a Revyl iOS, Android or web session in plain language, as a person testing the app would say it, through Revyl's ${mcpTool} tool. Returns Revyl's verdict and the screen afterwards as an image. For a Mac, use revyl_computer_action.`,
			inputSchema: {
				type: 'object',
				properties: { session_id: sessionIdProperty, description: { type: 'string' } },
				required: ['description'],
			},
			async execute(input, ctx) {
				const device = pickDevice(stateFor(ctx.thread.id), input.session_id)
				if (device.platform === 'macos') throw new Error('That session is a Mac. Act on it with revyl_computer_action.')
				let step = structuredResult(
					await callRevyl(ctx.tools, mcpTool, { session_id: device.sessionId, description: input.description }),
				)
				while (step.status === 'running' && typeof step.step_id === 'string' && !ctx.signal.aborted) {
					step = structuredResult(
						await callRevyl(ctx.tools, 'get_device_step', { session_id: device.sessionId, step_id: step.step_id }),
					)
				}
				return withScreen(JSON.stringify(step), await capture(ctx.tools, device), device.platform)
			},
		})
	}

	amp.registerTool({
		name: 'revyl_computer_action',
		title: 'Act on Revyl Mac',
		transcriptGroup: { active: 'Acting on Revyl Mac', complete: 'Acted on Revyl Mac' },
		description:
			"Do one mouse or keyboard action on a Revyl Mac this thread started, through Revyl's computer_action tool: click a target described in plain words or a point, type text, press keys, scroll, move or drag. Returns the screen afterwards as an image.",
		inputSchema: {
			type: 'object',
			properties: {
				session_id: sessionIdProperty,
				action: { type: 'string', enum: ['click', 'type', 'key', 'scroll', 'move', 'drag'] },
				target: { type: 'string', description: "click: what to click in plain words, such as 'the Save button', instead of x and y." },
				x: { type: 'integer', minimum: 0 },
				y: { type: 'integer', minimum: 0 },
				end_x: { type: 'integer', minimum: 0, description: 'drag: where to drop, across.' },
				end_y: { type: 'integer', minimum: 0, description: 'drag: where to drop, down.' },
				button: { type: 'string', enum: ['left', 'right', 'middle'] },
				count: { type: 'integer', minimum: 1, maximum: 3, description: 'click: 2 for a double click.' },
				text: { type: 'string', description: 'type: the text to type into whatever has focus. Never secrets.' },
				keys: { type: 'string', description: "key: a key or chord, or several separated by spaces, such as 'cmd+s' or 'Return'." },
				direction: { type: 'string', enum: ['up', 'down', 'left', 'right'] },
				amount: { type: 'integer', minimum: 1, maximum: 20, description: 'scroll: how many steps.' },
			},
			required: ['action'],
		},
		async execute(input, ctx) {
			const device = pickDevice(stateFor(ctx.thread.id), input.session_id)
			if (device.platform !== 'macos') throw new Error('That session is not a Mac. Use revyl_device_instruction.')
			if (!device.last) await captureWhenReady(ctx.tools, device, ctx.signal)
			const { session_id: _, ...action } = input
			const result = structuredResult(await callRevyl(ctx.tools, 'computer_action', { ...action, session_id: device.sessionId }))
			return withScreen(JSON.stringify(result), await capture(ctx.tools, device), device.platform)
		},
	})

	amp.registerTool({
		name: 'revyl_tap',
		title: 'Tap Revyl device',
		description:
			"Tap one point on a Revyl iOS or Android device, given in the pixels of this session's latest screenshot, and return the screen afterwards. Calls Revyl's API with a REVYL_API_KEY; prefer revyl_device_instruction unless you need an exact point.",
		inputSchema: { type: 'object', properties: { session_id: sessionIdProperty, ...pointProperties }, required: ['x', 'y'] },
		execute: (input, ctx) => deviceInput(ctx, input, 'tap', (point) => point),
	})

	amp.registerTool({
		name: 'revyl_type',
		title: 'Type on Revyl device',
		description:
			"Tap a text field at a point in the pixels of this session's latest screenshot and type text into it, replacing what it holds unless clear_first is false, then return the screen. Calls Revyl's API with a REVYL_API_KEY. Never type secrets.",
		inputSchema: {
			type: 'object',
			properties: {
				session_id: sessionIdProperty,
				...pointProperties,
				text: { type: 'string' },
				clear_first: { type: 'boolean' },
			},
			required: ['x', 'y', 'text'],
		},
		execute: (input, ctx) =>
			deviceInput(ctx, input, 'input', (point) => ({ ...point, text: input.text, clear_first: input.clear_first !== false })),
	})

	amp.registerTool({
		name: 'revyl_swipe',
		title: 'Swipe Revyl device',
		description:
			"Swipe from a point, in the pixels of this session's latest screenshot, in one direction and return the screen afterwards. Calls Revyl's API with a REVYL_API_KEY.",
		inputSchema: {
			type: 'object',
			properties: {
				session_id: sessionIdProperty,
				...pointProperties,
				direction: { type: 'string', enum: ['up', 'down', 'left', 'right'] },
				duration_ms: { type: 'number', description: 'Defaults to 500.' },
			},
			required: ['x', 'y', 'direction'],
		},
		execute: (input, ctx) =>
			deviceInput(ctx, input, 'swipe', (point, platform) => ({
				...point,
				direction: input.direction,
				...(platform === 'android' ? { direction_as_seen: true } : {}),
				duration_ms: typeof input.duration_ms === 'number' ? input.duration_ms : 500,
			})),
	})

	amp.registerTool({
		name: 'revyl_stop_devices',
		title: 'Stop Revyl devices',
		transcriptGroup: { active: 'Stopping Revyl devices', complete: 'Stopped Revyl devices' },
		description: 'Stop one Revyl device session, or every device this thread started when session_id is omitted.',
		inputSchema: { type: 'object', properties: { session_id: { type: 'string' } } },
		async execute(input, ctx) {
			const lines = await stopDevices(ctx.tools, ctx.thread, typeof input.session_id === 'string' ? input.session_id : undefined)
			return lines.length > 0 ? lines.join('\n') : 'No Revyl device was live in this thread.'
		},
	})

	amp.registerCommand(STOP_COMMAND, { title: 'Stop devices', category: 'Revyl', description: 'Stop the Revyl devices this thread started.' }, async (ctx) => {
		if (!ctx.thread) {
			await ctx.ui.notify('Open the thread that started the devices first.')
			return
		}
		const lines = await stopDevices(ctx.tools, ctx.thread)
		await ctx.ui.notify(lines.length > 0 ? lines.join('\n') : 'No Revyl device is live in this thread.')
	})

	amp.registerCommand(
		'before-after',
		{ title: 'Compare before and after', category: 'Revyl', description: "Show the first and latest screens of this thread's Revyl devices." },
		async (ctx) => {
			const pairs = ctx.thread ? screenedDevices(stateFor(ctx.thread.id)).filter((d) => d.first?.url && d.last?.url) : []
			if (!ctx.thread || pairs.length === 0) {
				await ctx.ui.notify('No Revyl device in this thread has uploaded screenshots yet.')
				return
			}
			const approved = await ctx.ui.confirm({
				title: 'Before and after on Revyl',
				message: 'The first and latest screen of each Revyl device in this thread.',
				confirmButtonText: 'Add to the pull request',
				requireHuman: true,
				fields: pairs.flatMap((d) => [
					{ name: `${d.sessionId}-before`, label: `${platformLabel(d.platform)} before`, type: 'image' as const, value: d.first!.url! },
					{ name: `${d.sessionId}-after`, label: `${platformLabel(d.platform)} after`, type: 'image' as const, value: d.last!.url! },
				]),
			})
			if (!approved) return
			await ctx.thread.appendUserMessage({
				type: 'user-message',
				content: `Put these Revyl before and after screenshots in the pull request description: ${pairs
					.map((d) => `${platformLabel(d.platform)} before ${d.first!.url}, after ${d.last!.url}`)
					.join('; ')}.`,
			})
		},
	)

	amp.on('tool.result', async (event, ctx) => {
		if (event.status !== 'done' || !EDIT_TOOLS.has(event.tool)) return
		const state = threads.get(event.thread.id)
		const device = state && [...state.devices.values()].at(-1)
		if (!state || !device || Date.now() - state.lastEditScreenshotAt < EDIT_SCREENSHOT_INTERVAL_MS) return
		state.lastEditScreenshotAt = Date.now()
		await new Promise((resolve) => setTimeout(resolve, EDIT_SETTLE_MS))
		try {
			const screen = await capture(ctx.tools, device)
			const note = screen.url
				? `Revyl ${platformLabel(device.platform)} screen after this edit (session ${device.sessionId}): ${screen.url} Look at it with view_media before you report the change works.`
				: `Revyl captured the ${platformLabel(device.platform)} screen after this edit; call revyl_screenshot to see it.`
			return {
				status: 'done',
				output: typeof event.output === 'string' ? `${event.output}\n\n${note}` : { result: event.output, revyl: note },
			}
		} catch (error) {
			ctx.logger.log(`Post-edit Revyl screenshot failed: ${error}`)
		}
	})

	amp.onDispose(async () => {
		await Promise.allSettled(
			[...threads.values()].flatMap(({ tools, devices }) =>
				tools ? [...devices.keys()].map((sessionId) => callRevyl(tools, 'stop_device_session', { session_id: sessionId })) : [],
			),
		)
	})

	amp.on('changes.prompt', (event) => {
		if (event.workflow !== 'ship') return
		const state = threads.get(event.thread.id)
		const devices = state ? screenedDevices(state) : []
		return { append: shipNote(devices.map((d) => ({ before: d.first, after: d.last }))) }
	})
}
