import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import type { BbPluginApi, PluginAgentToolContentPart, PluginAgentToolResult } from "@get-bb/plugin-sdk";
import {
  REALTIME_DEVICES_CHANGED,
  REALTIME_SIGN_IN_CHANGED,
  SIGN_IN_ROUTE,
  rpcContract,
  type DeviceView,
  type SignInStatus,
} from "./contract.ts";
import {
  DEFAULT_MCP_URL,
  RevylMcpClient,
  RevylSignInRequiredError,
  resultText,
  type McpToolResult,
  type StoredSignIn,
} from "./revyl.ts";

const CLIENT_NAME = "Revyl for bb";
const CLIENT_VERSION = "0.1.0";
const API_KEY_NOTE = "bb signs in to Revyl with an API key. Clear it in Settings → Revyl, and unset REVYL_API_KEY in bb's environment, to sign in with the browser instead.";
const STEP_POLL_LIMIT = 120;
const STOP_CONFIRM_POLLS = 10;
const STOP_CONFIRM_INTERVAL_MS = 2_000;
const MAX_TEXT_CHARS = 20_000;
const SIGN_IN_WAIT_MS = 10 * 60_000;
const DEDICATED_TOOLS: Record<string, string> = {
  start_device_session: "revyl_start_device",
  stop_device_session: "revyl_stop_device",
  screenshot: "revyl_screenshot",
  device_instruction: "revyl_device_instruction",
  device_validation: "revyl_device_validation",
  computer_action: "revyl_computer_action",
  device_action: "revyl_device_action",
};
const PLATFORMS = ["ios", "android", "web", "macos"];
const START_STRINGS = ["app_id", "build_id", "branch", "from_snapshot", "name", "computer_id", "computer_name", "intent"];
const COMPUTER_ACTION_FIELDS = ["action", "target", "x", "y", "end_x", "end_y", "button", "count", "text", "keys", "direction", "amount"];

interface Screen {
  mimeType: string;
  data: string;
}

interface StoredDevice {
  sessionId: string;
  platform: string;
  appId: string | null;
  viewerUrl: string | null;
  computerId?: string | null;
  startedAt: string;
  stoppedAt: string | null;
  stopMessage: string | null;
  screenshotRevision: number;
}

type ToolInput = Record<string, unknown>;

export function structuredResult(result: McpToolResult): Record<string, unknown> {
  if (result.structuredContent) return result.structuredContent;
  const text = resultText(result);
  if (!text) return {};
  try {
    const parsed: unknown = JSON.parse(text);
    return typeof parsed === "object" && parsed !== null && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : { text };
  } catch {
    return { text };
  }
}

export function screenOf(result: McpToolResult): Screen | undefined {
  const image = result.content?.find((block) => block.type === "image" && block.data);
  return image?.data ? { mimeType: image.mimeType ?? "image/jpeg", data: image.data } : undefined;
}

const clip = (text: string): string =>
  text.length > MAX_TEXT_CHARS ? `${text.slice(0, MAX_TEXT_CHARS)}\n[truncated]` : text;

const errorMessage = (error: unknown): string => (error instanceof Error ? error.message : String(error));

function optionalString(input: ToolInput, key: string): string | undefined {
  const value = input[key];
  return typeof value === "string" && value.trim() ? value.trim() : undefined;
}

function view(device: StoredDevice): DeviceView {
  return {
    sessionId: device.sessionId,
    platform: device.platform,
    appId: device.appId,
    viewerUrl: device.viewerUrl,
    computerId: device.computerId ?? null,
    startedAt: device.startedAt,
    stoppedAt: device.stoppedAt,
    stopMessage: device.stopMessage,
    screenshotRevision: device.screenshotRevision,
  };
}

export default async function plugin(bb: BbPluginApi) {
  const settings = bb.settings.define({
    mcpUrl: {
      type: "string",
      label: "Revyl MCP server",
      description: "The hosted Revyl MCP endpoint. Change it only to test another Revyl environment.",
      default: DEFAULT_MCP_URL,
    },
    apiKey: {
      type: "string",
      label: "Revyl API key",
      description:
        "A personal Revyl API key from Revyl Settings → API Keys. When set, bb uses it instead of the browser sign-in, which suits a remote or headless bb. Without it, bb uses REVYL_API_KEY from its environment when that is set.",
      secret: true,
    },
  });
  const db = bb.storage.database();
  bb.storage.migrate(db, [
    "CREATE TABLE sign_in (id INTEGER PRIMARY KEY CHECK (id = 1), value TEXT NOT NULL)",
    "CREATE TABLE screenshots (session_id TEXT NOT NULL, which TEXT NOT NULL, mime_type TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY (session_id, which))",
  ]);

  const signInStore = {
    async load(): Promise<StoredSignIn> {
      const row = db.prepare("SELECT value FROM sign_in WHERE id = 1").get() as { value: string } | undefined;
      return row ? (JSON.parse(row.value) as StoredSignIn) : {};
    },
    async save(value: StoredSignIn): Promise<void> {
      db.prepare("INSERT INTO sign_in (id, value) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value").run(
        JSON.stringify(value),
      );
    },
  };

  let client: RevylMcpClient | undefined;
  async function revyl(): Promise<RevylMcpClient> {
    const { mcpUrl, apiKey } = await settings.get();
    const url = mcpUrl.trim() || DEFAULT_MCP_URL;
    const key = apiKey?.trim() || process.env.REVYL_API_KEY?.trim() || undefined;
    if (client?.mcpUrl !== url || client.apiKey !== key) {
      client = new RevylMcpClient({ mcpUrl: url, store: signInStore, clientName: CLIENT_NAME, clientVersion: CLIENT_VERSION, apiKey: key });
    }
    return client;
  }
  settings.onChange(() => {
    client = undefined;
  });

  const baseUrl = (): string => (bb.server.experimental_appUrl ?? bb.server.loopbackBaseUrl).replace(/\/+$/, "");
  const routeUrl = (route: string): string => `${baseUrl()}/api/v1/plugins/${encodeURIComponent(bb.pluginId)}/http${route}`;
  const signInHint = (): string =>
    `Revyl is not signed in. Ask the person to open ${routeUrl(SIGN_IN_ROUTE)} in their browser and sign in to Revyl (or run \`bb revyl-devices sign-in\`), or to set a Revyl API key in bb's Settings → Revyl, then call this tool again.`;

  const threadKey = (threadId: string): string => `thread:${threadId}`;
  async function devicesOf(threadId: string): Promise<StoredDevice[]> {
    return (await bb.storage.kv.get<StoredDevice[]>(threadKey(threadId))) ?? [];
  }
  const deviceWrites = new Map<string, Promise<unknown>>();
  function changeDevices<T>(threadId: string, change: (devices: StoredDevice[]) => T): Promise<T> {
    const write = (deviceWrites.get(threadId) ?? Promise.resolve())
      .catch(() => undefined)
      .then(async () => {
        const devices = await devicesOf(threadId);
        const result = change(devices);
        if (devices.length > 0) await bb.storage.kv.set(threadKey(threadId), devices);
        else await bb.storage.kv.delete(threadKey(threadId));
        bb.realtime.publish(REALTIME_DEVICES_CHANGED, { threadId });
        return result;
      });
    deviceWrites.set(threadId, write);
    return write;
  }
  function updateDevice(threadId: string, sessionId: string, change: (device: StoredDevice) => void): Promise<StoredDevice> {
    return changeDevices(threadId, (devices) => {
      const device = devices.find((candidate) => candidate.sessionId === sessionId);
      if (!device) throw new Error(`Session ${sessionId} was not started in this thread.`);
      change(device);
      return device;
    });
  }

  async function pickDevice(threadId: string, sessionId: unknown): Promise<StoredDevice> {
    const live = (await devicesOf(threadId)).filter((device) => device.stoppedAt === null);
    if (typeof sessionId === "string" && sessionId) {
      const device = live.find((candidate) => candidate.sessionId === sessionId);
      if (!device) throw new Error(`No live device with session_id ${sessionId} was started in this thread.`);
      return device;
    }
    if (live.length === 1) return live[0];
    throw new Error(
      live.length === 0
        ? "No Revyl device is live in this thread. Start one with revyl_start_device."
        : `Several devices are live; pass session_id, one of ${live.map((d) => `${d.sessionId} (${d.platform})`).join(", ")}.`,
    );
  }

  const keepScreenshot = db.prepare(
    "INSERT INTO screenshots (session_id, which, mime_type, data) VALUES (?, ?, ?, ?) ON CONFLICT (session_id, which) DO UPDATE SET mime_type = excluded.mime_type, data = excluded.data",
  );

  async function keepScreen(threadId: string, device: StoredDevice, screen: Screen): Promise<void> {
    const bytes = Buffer.from(screen.data, "base64");
    if (device.screenshotRevision === 0) keepScreenshot.run(device.sessionId, "first", screen.mimeType, bytes);
    keepScreenshot.run(device.sessionId, "last", screen.mimeType, bytes);
    await updateDevice(threadId, device.sessionId, (stored) => {
      stored.screenshotRevision += 1;
    });
  }

  async function capture(threadId: string, device: StoredDevice, signal?: AbortSignal): Promise<Screen> {
    const result = await (await revyl()).callTool("screenshot", { session_id: device.sessionId }, signal);
    const screen = screenOf(result);
    if (!screen) throw new Error(resultText(result) ?? "Revyl returned no screen.");
    await keepScreen(threadId, device, screen);
    return screen;
  }

  const withScreen = (text: string, screen: Screen): PluginAgentToolResult => ({
    content: [
      { type: "text", text: clip(text) },
      { type: "image", data: screen.data, mimeType: screen.mimeType },
    ],
  });

  async function act(threadId: string, device: StoredDevice, tool: string, args: ToolInput, signal: AbortSignal): Promise<PluginAgentToolResult> {
    const result = await (await revyl()).callTool(tool, args, signal);
    const text = JSON.stringify(structuredResult(result));
    const screen = screenOf(result);
    if (!screen) return { content: [{ type: "text", text: `${text}\nCall revyl_screenshot to see the screen.` }] };
    await keepScreen(threadId, device, screen);
    return withScreen(text, screen);
  }

  async function runTool(execute: () => Promise<PluginAgentToolResult>): Promise<PluginAgentToolResult> {
    try {
      return await execute();
    } catch (error) {
      const text = error instanceof RevylSignInRequiredError ? `${error.message} ${signInHint()}` : errorMessage(error);
      return { content: [{ type: "text", text }], isError: true };
    }
  }

  async function sessionEnded(sessionId: string, signal?: AbortSignal): Promise<boolean> {
    const mcp = await revyl();
    for (let poll = 0; poll < STOP_CONFIRM_POLLS; poll++) {
      if (poll > 0) await new Promise((resolve) => setTimeout(resolve, STOP_CONFIRM_INTERVAL_MS));
      const session = structuredResult(await mcp.callTool("get_device_session", { session_id: sessionId }, signal));
      if (typeof session.ended_at === "string") return true;
    }
    return false;
  }

  async function stopDevice(threadId: string, device: StoredDevice, signal?: AbortSignal): Promise<StoredDevice> {
    const stopped = structuredResult(
      await (await revyl()).callTool("stop_device_session", { session_id: device.sessionId }, signal),
    );
    const message = typeof stopped.message === "string" ? stopped.message : null;
    const saving = (stopped.persistent as { state?: unknown } | undefined)?.state === "stopping";
    const confirmed =
      stopped.stopped === true || saving || (stopped.request_accepted === true && (await sessionEnded(device.sessionId, signal)));
    if (!confirmed) {
      throw new Error(`Revyl has not confirmed that ${device.sessionId} stopped: ${message ?? "still stopping"}. Try again shortly.`);
    }
    return updateDevice(threadId, device.sessionId, (stored) => {
      stored.stoppedAt = new Date().toISOString();
      stored.stopMessage = message;
    });
  }

  async function stopThreadDevices(threadId: string): Promise<{ lines: string[]; failed: string[] }> {
    const lines: string[] = [];
    const failed: string[] = [];
    for (const device of (await devicesOf(threadId)).filter((candidate) => candidate.stoppedAt === null)) {
      try {
        await stopDevice(threadId, device);
        lines.push(`${device.sessionId}: stopped`);
      } catch (error) {
        failed.push(device.sessionId);
        lines.push(`${device.sessionId}: not stopped (${errorMessage(error)})`);
      }
    }
    return { lines, failed };
  }

  const sessionIdProperty = {
    type: "string",
    description: "session_id from revyl_start_device. Optional when exactly one device is live in this thread.",
  };

  async function startDevice(threadId: string, args: ToolInput, signal?: AbortSignal): Promise<PluginAgentToolResult> {
    const started = structuredResult(await (await revyl()).callTool("start_device_session", args, signal));
    if (typeof started.session_id !== "string") throw new Error(`Revyl did not start a device: ${JSON.stringify(started)}`);
    const persistent = started.persistent as { computer_id?: unknown } | undefined;
    const createdPersistent = args.persistent === true || typeof args.from_snapshot === "string";
    const computerId =
      typeof persistent?.computer_id === "string"
        ? persistent.computer_id
        : typeof args.computer_id === "string"
          ? args.computer_id
          : createdPersistent
            ? started.session_id
            : null;
    const viewerUrl = started.viewer_url ?? started.computer_url;
    const device: StoredDevice = {
      sessionId: started.session_id,
      platform: typeof started.platform === "string" ? started.platform : String(args.platform),
      appId: typeof args.app_id === "string" ? args.app_id : null,
      viewerUrl: typeof viewerUrl === "string" ? viewerUrl : null,
      computerId,
      startedAt: new Date().toISOString(),
      stoppedAt: null,
      stopMessage: null,
      screenshotRevision: 0,
    };
    await changeDevices(threadId, (devices) => {
      devices.push(device);
    });
    const summary = `Started: ${JSON.stringify(started)}\nThe person can watch it live in the thread's Revyl device panel. Stop it with revyl_stop_device when you are done.`;
    try {
      return withScreen(summary, await capture(threadId, device, signal));
    } catch (error) {
      return `${summary}\nThe first screenshot failed (${errorMessage(error)}); call revyl_screenshot to wait for the device.`;
    }
  }

  bb.agents.registerTool({
    name: "revyl_start_device",
    description:
      "Start a Revyl cloud session and return its first screen as an image: an iOS or Android device with an app installed, a web browser on a Web app (platform web, app_id required), or a Mac computer (platform macos, no app). A Mac started with persistent keeps its disk when it stops, and computer_id or computer_name starts a stopped persistent Mac again; find them with revyl_call on list_persistent_computers. Sessions use the organization's device time until stopped, so start one only when the person asks for it or to check the app on one. Find app_id with revyl_call on Revyl's list_apps tool. The session appears live in the thread's Revyl device panel.",
    presentation: { label: { pending: "Starting a Revyl device", completed: "Started a Revyl device" } },
    parameters: {
      type: "object",
      properties: {
        platform: { type: "string", enum: PLATFORMS },
        app_id: { type: "string", description: "ios, android, web: the app's ID from list_apps; installs or opens its default build. Required for web." },
        build_id: { type: "string", description: "One exact build ID instead of the app's default build." },
        branch: { type: "string", description: "Use the newest completed build from this branch." },
        persistent: { type: "boolean", description: "macos: create a persistent Mac whose disk is saved when it stops." },
        from_snapshot: { type: "string", description: "macos: create a persistent Mac from this snapshot ID or name (list_computer_snapshots)." },
        name: { type: "string", description: "macos: a name for a new persistent Mac." },
        computer_id: { type: "string", description: "macos: start this stopped persistent Mac again." },
        computer_name: { type: "string", description: "macos: start the stopped persistent Mac with this name again." },
        intent: { type: "string", description: "What the session is for, in a few plain words. No secrets or code." },
      },
      required: ["platform"],
      additionalProperties: false,
    },
    execute: (rawInput, { threadId, signal }) =>
      runTool(async () => {
        const input = rawInput as ToolInput;
        if (!PLATFORMS.includes(String(input.platform))) throw new Error(`platform must be one of ${PLATFORMS.join(", ")}.`);
        const args: ToolInput = { platform: input.platform };
        for (const key of START_STRINGS) {
          const value = optionalString(input, key);
          if (value) args[key] = value;
        }
        if (input.persistent === true) args.persistent = true;
        return startDevice(threadId, args, signal);
      }),
  });

  bb.agents.registerTool({
    name: "revyl_screenshot",
    description: "Return the current screen of a Revyl device this thread started, as an image. Waits for a device that is still booting.",
    presentation: { label: { pending: "Looking at the Revyl device", completed: "Looked at the Revyl device" } },
    parameters: { type: "object", properties: { session_id: sessionIdProperty }, additionalProperties: false },
    execute: (rawInput, { threadId, signal }) =>
      runTool(async () => {
        const device = await pickDevice(threadId, (rawInput as ToolInput).session_id);
        return withScreen(`Screen of ${device.sessionId} (${device.platform}).`, await capture(threadId, device, signal));
      }),
  });

  for (const [name, mcpTool, verb] of [
    ["revyl_device_instruction", "device_instruction", "Do one step on the app"],
    ["revyl_device_validation", "device_validation", "Check the screen"],
  ] as const) {
    bb.agents.registerTool({
      name,
      description: `${verb} of a Revyl iOS, Android or web session this thread started, described in plain language as a person testing the app would say it, through Revyl's ${mcpTool} tool. Returns Revyl's verdict and the screen afterwards as an image. For a Mac, use revyl_computer_action.`,
      presentation: { label: { pending: `${verb} on Revyl`, completed: `${verb} on Revyl` } },
      parameters: {
        type: "object",
        properties: { session_id: sessionIdProperty, description: { type: "string", minLength: 1 } },
        required: ["description"],
        additionalProperties: false,
      },
      execute: (rawInput, { threadId, signal }) =>
        runTool(async () => {
          const input = rawInput as ToolInput;
          const device = await pickDevice(threadId, input.session_id);
          if (device.platform === "macos") throw new Error("That session is a Mac. Act on it with revyl_computer_action.");
          const mcp = await revyl();
          let step = structuredResult(
            await mcp.callTool(mcpTool, { session_id: device.sessionId, description: String(input.description) }, signal),
          );
          for (let poll = 0; step.status === "running" && typeof step.step_id === "string"; poll++) {
            if (poll >= STEP_POLL_LIMIT || signal.aborted) throw new Error(`Step ${step.step_id} is still running.`);
            step = structuredResult(
              await mcp.callTool("get_device_step", { session_id: device.sessionId, step_id: step.step_id }, signal),
            );
          }
          const verdict = JSON.stringify(step);
          try {
            return withScreen(verdict, await capture(threadId, device, signal));
          } catch (error) {
            return `${verdict}\nThe screenshot after the step failed (${errorMessage(error)}); call revyl_screenshot to see the screen. Don't repeat the step.`;
          }
        }),
    });
  }

  bb.agents.registerTool({
    name: "revyl_computer_action",
    description:
      "Do one mouse or keyboard action on a Revyl Mac this thread started: click a target described in plain words or a point, type text, press keys, scroll, move or drag. Returns the screen afterwards as an image, with its size in the pixels x and y use.",
    presentation: { label: { pending: "Acting on the Revyl Mac", completed: "Acted on the Revyl Mac" } },
    parameters: {
      type: "object",
      properties: {
        session_id: sessionIdProperty,
        action: { type: "string", enum: ["click", "type", "key", "scroll", "move", "drag"] },
        target: { type: "string", description: "click: what to click in plain words, such as 'the Save button', instead of x and y." },
        x: { type: "integer", minimum: 0 },
        y: { type: "integer", minimum: 0 },
        end_x: { type: "integer", minimum: 0, description: "drag: where to drop, across." },
        end_y: { type: "integer", minimum: 0, description: "drag: where to drop, down." },
        button: { type: "string", enum: ["left", "right", "middle"] },
        count: { type: "integer", minimum: 1, maximum: 3, description: "click: 2 for a double click." },
        text: { type: "string", description: "type: the text to type into whatever has focus." },
        keys: { type: "string", description: "key: a key or chord, or several separated by spaces, such as 'cmd+s' or 'Return'." },
        direction: { type: "string", enum: ["up", "down", "left", "right"] },
        amount: { type: "integer", minimum: 1, maximum: 20, description: "scroll: how many steps." },
      },
      required: ["action"],
      additionalProperties: false,
    },
    execute: (rawInput, { threadId, signal }) =>
      runTool(async () => {
        const input = rawInput as ToolInput;
        const device = await pickDevice(threadId, input.session_id);
        if (device.platform !== "macos") throw new Error("That session is not a Mac. Use revyl_device_action or revyl_device_instruction.");
        const args: ToolInput = { session_id: device.sessionId };
        for (const key of COMPUTER_ACTION_FIELDS) if (input[key] !== undefined) args[key] = input[key];
        return act(threadId, device, "computer_action", args, signal);
      }),
  });

  bb.agents.registerTool({
    name: "revyl_device_action",
    description:
      "Do up to 10 direct actions in order on a Revyl iOS, Android or web session this thread started, through Revyl's device_action tool: tap, double_tap, long_press, type, swipe, key, back, go_home, open_url, launch_app, kill_app, drag, clear_text, scroll and select on web, and more. Name what to press in target, in plain words, or give x and y. Returns the outcome and the screen afterwards. Use it for steps you can name exactly; for a goal, use revyl_device_instruction. revyl_tools with tool device_action shows every action type and field. For a Mac, use revyl_computer_action.",
    presentation: { label: { pending: "Acting on the Revyl device", completed: "Acted on the Revyl device" } },
    parameters: {
      type: "object",
      properties: {
        session_id: sessionIdProperty,
        actions: {
          type: "array",
          minItems: 1,
          maxItems: 10,
          description: "Actions such as { type: 'tap', target: 'the Sign in button' } or { type: 'type', target: 'Email field', text: 'a@b.co' }.",
          items: { type: "object", properties: { type: { type: "string" } }, required: ["type"], additionalProperties: true },
        },
      },
      required: ["actions"],
      additionalProperties: false,
    },
    execute: (rawInput, { threadId, signal }) =>
      runTool(async () => {
        const input = rawInput as ToolInput;
        const device = await pickDevice(threadId, input.session_id);
        if (device.platform === "macos") throw new Error("That session is a Mac. Act on it with revyl_computer_action.");
        return act(threadId, device, "device_action", { session_id: device.sessionId, actions: input.actions }, signal);
      }),
  });

  bb.agents.registerTool({
    name: "revyl_stop_device",
    description: "Stop a Revyl device this thread started, or every live one when session_id is omitted. Always stop devices when the work on them is done.",
    presentation: { label: { pending: "Stopping Revyl devices", completed: "Stopped Revyl devices" } },
    parameters: { type: "object", properties: { session_id: sessionIdProperty }, additionalProperties: false },
    execute: (rawInput, { threadId, signal }) =>
      runTool(async () => {
        const sessionId = (rawInput as ToolInput).session_id;
        if (typeof sessionId === "string" && sessionId) {
          const device = await stopDevice(threadId, await pickDevice(threadId, sessionId), signal);
          return `${device.sessionId}: ${device.stopMessage ?? "stopped"}`;
        }
        const { lines, failed } = await stopThreadDevices(threadId);
        if (lines.length === 0) return "No Revyl device is live in this thread.";
        return failed.length > 0 ? { content: [{ type: "text", text: lines.join("\n") }], isError: true } : lines.join("\n");
      }),
  });

  bb.agents.registerTool({
    name: "revyl_tools",
    description:
      "List the other tools Revyl's hosted MCP server offers (apps, builds, tests, runs, Atlas, persistent Macs and snapshots), to call with revyl_call. Pass tool to get that tool's input schema before calling it.",
    presentation: { label: { pending: "Listing Revyl tools", completed: "Listed Revyl tools" }, suppress: true },
    parameters: {
      type: "object",
      properties: { tool: { type: "string", description: "A tool name from the list; returns its description and input schema." } },
      additionalProperties: false,
    },
    execute: (rawInput, { signal }) =>
      runTool(async () => {
        const available = (await (await revyl()).listTools(signal)).filter((tool) => !(tool.name in DEDICATED_TOOLS));
        const name = optionalString(rawInput as ToolInput, "tool");
        if (!name) return clip(available.map((tool) => `- ${tool.name}: ${tool.description ?? ""}`).join("\n"));
        const tool = available.find((candidate) => candidate.name === name);
        if (!tool) throw new Error(`Revyl has no tool named ${name} for revyl_call.`);
        return clip(JSON.stringify({ name: tool.name, description: tool.description, inputSchema: tool.inputSchema ?? {} }));
      }),
  });

  bb.agents.registerTool({
    name: "revyl_call",
    description:
      "Call one of Revyl's hosted MCP tools by name with its arguments, such as list_apps, list_builds, list_tests or run_test. Use revyl_tools to see them. Device start, screenshot, steps and stop have their own revyl_* tools.",
    presentation: { label: { pending: "Calling Revyl", completed: "Called Revyl" } },
    parameters: {
      type: "object",
      properties: {
        tool: { type: "string", minLength: 1 },
        arguments: { type: "object", description: "The tool's arguments as an object.", additionalProperties: true },
      },
      required: ["tool"],
      additionalProperties: false,
    },
    execute: (rawInput, { signal }) =>
      runTool(async () => {
        const input = rawInput as ToolInput;
        const tool = String(input.tool);
        const dedicated = DEDICATED_TOOLS[tool];
        if (dedicated) throw new Error(`Use ${dedicated} instead, so the thread's Revyl device panel can follow the device.`);
        const args = typeof input.arguments === "object" && input.arguments !== null ? (input.arguments as ToolInput) : {};
        const result = await (await revyl()).callTool(tool, args, signal);
        const content: PluginAgentToolContentPart[] = [];
        for (const block of result.content ?? []) {
          if (block.type === "text" && block.text) content.push({ type: "text", text: clip(block.text) });
          if (block.type === "image" && block.data) content.push({ type: "image", data: block.data, mimeType: block.mimeType ?? "image/png" });
        }
        if (content.length === 0) content.push({ type: "text", text: clip(JSON.stringify(result.structuredContent ?? {})) });
        return { content };
      }),
  });

  async function signInStatus(): Promise<SignInStatus> {
    const mcp = await revyl();
    return { signedIn: await mcp.isSignedIn(), usesApiKey: mcp.usesApiKey, signInUrl: routeUrl(SIGN_IN_ROUTE) };
  }

  bb.rpc.register(rpcContract, {
    threadDevices: async ({ threadId }) => ({ ...(await signInStatus()), devices: (await devicesOf(threadId)).map(view) }),
    signInStatus,
    async screenshot({ threadId, sessionId }) {
      const device = (await devicesOf(threadId)).find((candidate) => candidate.sessionId === sessionId);
      if (!device) return { dataUrl: null, revision: 0 };
      const row = db
        .prepare("SELECT mime_type, data FROM screenshots WHERE session_id = ? AND which = 'last'")
        .get(sessionId) as { mime_type: string; data: Uint8Array } | undefined;
      return {
        dataUrl: row ? `data:${row.mime_type};base64,${Buffer.from(row.data).toString("base64")}` : null,
        revision: device.screenshotRevision,
      };
    },
    async refreshScreenshot({ threadId, sessionId }) {
      const device = await pickDevice(threadId, sessionId);
      await capture(threadId, device);
      return view((await devicesOf(threadId)).find((candidate) => candidate.sessionId === sessionId) ?? device);
    },
    async stopDevice({ threadId, sessionId }) {
      return view(await stopDevice(threadId, await pickDevice(threadId, sessionId)));
    },
    async reopenComputer({ threadId, sessionId }) {
      const devices = await devicesOf(threadId);
      const computerId = devices.find((candidate) => candidate.sessionId === sessionId)?.computerId;
      if (!computerId) throw new Error(`Session ${sessionId} is not a persistent Mac this thread started.`);
      if (devices.some((candidate) => candidate.computerId === computerId && candidate.stoppedAt === null)) {
        throw new Error("That Mac is already running in this thread.");
      }
      await startDevice(threadId, { platform: "macos", computer_id: computerId });
      return { ok: true };
    },
    async signOut() {
      await (await revyl()).signOut();
      bb.realtime.publish(REALTIME_SIGN_IN_CHANGED, null);
      return signInStatus();
    },
  });

  // Revyl's authorization server accepts loopback redirects only at
  // /callback, so the sign-in listens on its own loopback port, as CLI MCP
  // clients do, rather than on a bb plugin route.
  let callbackServer: Server | undefined;
  function closeCallbackServer(): void {
    callbackServer?.close();
    callbackServer = undefined;
  }
  bb.onDispose(closeCallbackServer);

  async function startSignIn(): Promise<string> {
    closeCallbackServer();
    const mcp = await revyl();
    const server = createServer((request, response) => {
      const url = new URL(request.url ?? "/", "http://127.0.0.1");
      if (request.method !== "GET" || url.pathname !== "/callback") {
        response.writeHead(404).end();
        return;
      }
      const reply = (status: number, title: string, detail: string) =>
        response.writeHead(status, { "content-type": "text/html; charset=utf-8" }).end(resultPage(title, detail));
      mcp.completeSignIn(url.searchParams).then(
        () => {
          bb.realtime.publish(REALTIME_SIGN_IN_CHANGED, null);
          reply(200, "Signed in to Revyl", "bb can use Revyl now. Close this tab and go back to your thread.");
          closeCallbackServer();
        },
        (error: unknown) => reply(400, "Revyl sign-in failed", errorMessage(error)),
      );
    });
    await new Promise<void>((resolve, reject) => {
      server.once("error", reject);
      server.listen(0, "127.0.0.1", resolve);
    });
    callbackServer = server;
    setTimeout(() => callbackServer === server && closeCallbackServer(), SIGN_IN_WAIT_MS).unref();
    return mcp.beginSignIn(`http://127.0.0.1:${(server.address() as AddressInfo).port}/callback`);
  }

  bb.http.route("GET", SIGN_IN_ROUTE, async (context) => {
    if ((await revyl()).usesApiKey) {
      return context.html(resultPage("bb uses a Revyl API key", API_KEY_NOTE));
    }
    try {
      return context.redirect(await startSignIn());
    } catch (error) {
      closeCallbackServer();
      return context.html(resultPage("Could not start the Revyl sign-in", errorMessage(error)), 502);
    }
  });

  bb.events.on("thread.archived", async ({ thread }) => {
    await stopThreadDevices(thread.id);
  });
  bb.events.on("thread.deleted", async ({ thread }) => {
    const { failed } = await stopThreadDevices(thread.id);
    const forget = db.prepare("DELETE FROM screenshots WHERE session_id = ?");
    await changeDevices(thread.id, (devices) => {
      const kept = devices.filter((device) => failed.includes(device.sessionId));
      for (const device of devices) if (!kept.includes(device)) forget.run(device.sessionId);
      devices.splice(0, devices.length, ...kept);
    });
    if (failed.length === 0) deviceWrites.delete(thread.id);
  });

  bb.cli.register({
    name: "revyl-devices",
    summary: "Revyl cloud devices for bb threads: sign in, list and stop devices",
    commands: [
      { name: "status", summary: "Show whether bb is signed in to Revyl", usage: "bb revyl-devices status" },
      { name: "sign-in", summary: "Print the page that signs bb in to Revyl", usage: "bb revyl-devices sign-in" },
      { name: "sign-out", summary: "Forget the Revyl sign-in", usage: "bb revyl-devices sign-out" },
      { name: "devices", summary: "List the devices a thread started", usage: "bb revyl-devices devices [--thread <thread-id>]" },
      { name: "stop", summary: "Stop every live device a thread started", usage: "bb revyl-devices stop [--thread <thread-id>]" },
    ],
    async run(argv, ctx) {
      const [command, ...rest] = argv;
      const flag = rest.indexOf("--thread");
      const threadId = flag >= 0 ? rest[flag + 1] : ctx.threadId;
      const needThread = () => {
        if (!threadId) throw new Error("Pass --thread <thread-id>, or run this inside a bb thread.");
        return threadId;
      };
      try {
        switch (command) {
          case "status": {
            const mcp = await revyl();
            if (mcp.usesApiKey) {
              await mcp.listTools();
              return { exitCode: 0, stdout: "Signed in to Revyl with an API key, and Revyl accepts it.\n" };
            }
            return { exitCode: 0, stdout: (await mcp.isSignedIn()) ? "Signed in to Revyl.\n" : `Not signed in. Open ${routeUrl(SIGN_IN_ROUTE)}\n` };
          }
          case "sign-in":
            if ((await revyl()).usesApiKey) return { exitCode: 0, stdout: `${API_KEY_NOTE}\n` };
            return { exitCode: 0, stdout: `Open this page in your browser and sign in to Revyl:\n${routeUrl(SIGN_IN_ROUTE)}\n` };
          case "sign-out": {
            const mcp = await revyl();
            await mcp.signOut();
            bb.realtime.publish(REALTIME_SIGN_IN_CHANGED, null);
            if (mcp.usesApiKey) return { exitCode: 1, stderr: `${API_KEY_NOTE}\n` };
            return { exitCode: 0, stdout: "Signed out of Revyl.\n" };
          }
          case "devices": {
            const devices = await devicesOf(needThread());
            const lines = devices.map((d) => `${d.sessionId}  ${d.platform}  ${d.stoppedAt ? `stopped ${d.stoppedAt}` : "live"}`);
            return { exitCode: 0, stdout: lines.length ? `${lines.join("\n")}\n` : "No devices.\n" };
          }
          case "stop": {
            const { lines, failed } = await stopThreadDevices(needThread());
            return { exitCode: failed.length > 0 ? 1 : 0, stdout: lines.length ? `${lines.join("\n")}\n` : "No live devices.\n" };
          }
          default:
            return { exitCode: 2, stderr: "Usage: bb revyl-devices status|sign-in|sign-out|devices|stop [--thread <id>]\n" };
        }
      } catch (error) {
        return { exitCode: 1, stderr: `${errorMessage(error)}\n` };
      }
    },
  });
}

function escapeHtml(text: string): string {
  return text.replace(/[&<>"']/g, (character) => `&#${character.charCodeAt(0)};`);
}

function resultPage(title: string, detail: string): string {
  return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>${escapeHtml(title)}</title><style>body{font:15px/1.5 system-ui,sans-serif;max-width:32rem;margin:15vh auto;padding:0 1.5rem;color:#222}h1{font-size:1.25rem}</style></head><body><h1>${escapeHtml(title)}</h1><p>${escapeHtml(detail)}</p></body></html>`;
}
