import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { DatabaseSync } from "node:sqlite";
import { afterEach, beforeEach, describe, test } from "node:test";
import plugin from "./server.ts";
import { devLoopSkillIsStale } from "./scripts/sync-skills.mjs";

const MCP_URL = "https://revyl.example/api/v1/mcp";
const AUTH = "https://auth.example/oauth/2.1";
const SCREEN = Buffer.from("screen").toString("base64");

type ToolResult = { content?: { type: string; text?: string; data?: string; mimeType?: string }[]; isError?: boolean };
type Tool = { name: string; execute: (input: unknown, context: { threadId: string; signal: AbortSignal }) => Promise<ToolResult | string> };
type McpHandler = (args: Record<string, unknown>) => Record<string, unknown>;

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
const toolResult = (structured: Record<string, unknown>) => ({
  content: [{ type: "text", text: JSON.stringify(structured) }],
  structuredContent: structured,
});
const screenResult = () => ({ content: [{ type: "image", data: SCREEN, mimeType: "image/png" }] });

class FakeRevyl {
  tools: Record<string, McpHandler> = { screenshot: screenResult };
  calls: { name: string; args: Record<string, unknown> }[] = [];
  listed: Record<string, unknown>[] = [];
  tokenRequests: URLSearchParams[] = [];
  rejectMcpCalls = 0;
  rejectedApiKey: string | undefined;
  mcpAuthorizations: string[] = [];
  registrations = 0;
  private issued = 0;
  private challenge = "";

  fetch = async (input: string | URL | Request, init: RequestInit = {}): Promise<Response> => {
    const url = new URL(input instanceof Request ? input.url : input);
    if (url.hostname === "127.0.0.1") return realFetch(input, init);
    if (url.href === "https://revyl.example/.well-known/oauth-protected-resource/api/v1/mcp") {
      return json({ resource: MCP_URL, authorization_servers: [AUTH], scopes_supported: ["workspace"] });
    }
    if (url.href === "https://auth.example/.well-known/oauth-authorization-server/oauth/2.1") {
      return json({
        issuer: AUTH,
        authorization_endpoint: `${AUTH}/authorize`,
        token_endpoint: `${AUTH}/token`,
        registration_endpoint: `${AUTH}/register`,
      });
    }
    if (url.href === `${AUTH}/register`) {
      this.registrations += 1;
      return json({ client_id: "bb-client" });
    }
    if (url.href === `${AUTH}/token`) {
      const form = new URLSearchParams(String(init.body));
      this.tokenRequests.push(form);
      if (form.get("grant_type") === "authorization_code") {
        const verifier = form.get("code_verifier") ?? "";
        if (createHash("sha256").update(verifier).digest("base64url") !== this.challenge) return json({ error: "invalid_grant" }, 400);
      }
      this.issued += 1;
      return json({ access_token: `access-${this.issued}`, refresh_token: "refresh", expires_in: 3600 });
    }
    if (url.href === MCP_URL) {
      const authorization = new Headers(init.headers).get("authorization") ?? "";
      this.mcpAuthorizations.push(authorization);
      if (this.rejectedApiKey && authorization === `Bearer ${this.rejectedApiKey}`) {
        return json({ detail: { error: "Authorization Error", code: "api_key_rejected", message: "Revyl rejected this API key." } }, 403);
      }
      if (this.rejectMcpCalls > 0) {
        this.rejectMcpCalls -= 1;
        return new Response("expired", { status: 401 });
      }
      const message = JSON.parse(String(init.body)) as { id: number; method: string; params: { name: string; arguments: Record<string, unknown> } };
      if (message.method === "tools/list") return json({ jsonrpc: "2.0", id: message.id, result: { tools: this.listed } });
      const { name, arguments: args } = message.params;
      this.calls.push({ name, args });
      const handler = this.tools[name];
      const result = handler ? handler(args) : { content: [{ type: "text", text: `no tool ${name}` }], isError: true };
      return json({ jsonrpc: "2.0", id: message.id, result });
    }
    return new Response("not found", { status: 404 });
  };

  rememberChallenge(authorizeUrl: string): void {
    this.challenge = new URL(authorizeUrl).searchParams.get("code_challenge") ?? "";
  }
}

const realFetch = globalThis.fetch;

function createHost() {
  const settings: { mcpUrl: string; apiKey?: string } = { mcpUrl: MCP_URL };
  const db = new DatabaseSync(":memory:");
  const kv = new Map<string, unknown>();
  const tools = new Map<string, Tool>();
  const routes = new Map<string, (context: unknown) => Promise<unknown>>();
  const events = new Map<string, (payload: unknown) => unknown>();
  const published: { channel: string; payload: unknown }[] = [];
  const disposers: (() => void)[] = [];
  let rpc: Record<string, (input?: unknown) => Promise<any>> = {};
  let cli: { run: (argv: string[], ctx: { threadId?: string }) => Promise<{ exitCode: number; stdout?: string; stderr?: string }> } | undefined;
  const bb = {
    pluginId: "revyl-devices",
    server: { loopbackBaseUrl: "http://127.0.0.1:4000" },
    settings: { define: () => ({ get: async () => ({ ...settings }), onChange: () => {} }) },
    storage: {
      database: () => db,
      migrate: (database: DatabaseSync, statements: string[]) => statements.forEach((statement) => database.exec(statement)),
      kv: {
        get: async (key: string) => structuredClone(kv.get(key)),
        set: async (key: string, value: unknown) => void kv.set(key, structuredClone(value)),
        delete: async (key: string) => void kv.delete(key),
      },
    },
    realtime: { publish: (channel: string, payload: unknown) => published.push({ channel, payload }) },
    agents: { registerTool: (tool: Tool) => tools.set(tool.name, tool) },
    rpc: { register: (_contract: unknown, handlers: typeof rpc) => (rpc = handlers) },
    http: { route: (method: string, path: string, handler: (context: unknown) => Promise<unknown>) => routes.set(`${method} ${path}`, handler) },
    events: { on: (name: string, handler: (payload: unknown) => unknown) => events.set(name, handler) },
    cli: { register: (command: typeof cli) => (cli = command) },
    onDispose: (dispose: () => void) => disposers.push(dispose),
  };
  return {
    bb,
    settings,
    published,
    tool: (name: string) => tools.get(name)!,
    route: (key: string) => routes.get(key)!,
    event: (name: string) => events.get(name)!,
    rpc: () => rpc,
    cli: () => cli!,
    dispose: () => {
      disposers.forEach((dispose) => dispose());
      db.close();
    },
  };
}

type Host = ReturnType<typeof createHost>;
const signal = new AbortController().signal;
const run = (host: Host, name: string, input: unknown, threadId = "thr_1") => host.tool(name).execute(input, { threadId, signal });
const textOf = (result: ToolResult | string) =>
  typeof result === "string" ? result : (result.content ?? []).map((part) => part.text ?? "").join("\n");

async function signIn(host: Host, revyl: FakeRevyl): Promise<void> {
  const redirect = (await host.route("GET /sign-in")({
    redirect: (location: string) => ({ location }),
    html: (body: string, status: number) => ({ body, status }),
  })) as { location: string };
  revyl.rememberChallenge(redirect.location);
  const authorize = new URL(redirect.location);
  const callback = new URL(authorize.searchParams.get("redirect_uri")!);
  callback.search = new URLSearchParams({ code: "code-1", state: authorize.searchParams.get("state")! }).toString();
  const response = await realFetch(callback);
  assert.equal(response.status, 200, await response.text());
}

async function startDevice(host: Host, revyl: FakeRevyl, platform = "ios", sessionId = "session-1") {
  revyl.tools.start_device_session = () => toolResult({ session_id: sessionId, platform, viewer_url: `https://app.example/sessions/${sessionId}` });
  return run(host, "revyl_start_device", { platform, app_id: "app-1" });
}

let host: Host;
let revyl: FakeRevyl;

const ambientApiKey = process.env.REVYL_API_KEY;

beforeEach(async () => {
  delete process.env.REVYL_API_KEY;
  revyl = new FakeRevyl();
  globalThis.fetch = revyl.fetch as typeof fetch;
  host = createHost();
  await plugin(host.bb as never);
});

afterEach(() => {
  host.dispose();
  globalThis.fetch = realFetch;
  if (ambientApiKey === undefined) delete process.env.REVYL_API_KEY;
  else process.env.REVYL_API_KEY = ambientApiKey;
});

describe("sign-in", () => {
  test("the sign-in page registers a loopback client with PKCE and stores the tokens", async () => {
    assert.match((await host.cli().run(["status"], {})).stdout ?? "", /Not signed in\. Open http:\/\/127\.0\.0\.1:4000\/api\/v1\/plugins\/revyl-devices\/http\/sign-in/);

    await signIn(host, revyl);

    const exchange = revyl.tokenRequests[0];
    assert.equal(exchange.get("grant_type"), "authorization_code");
    assert.equal(exchange.get("resource"), MCP_URL);
    assert.match(exchange.get("redirect_uri") ?? "", /^http:\/\/127\.0\.0\.1:\d+\/callback$/);
    assert.equal((await host.cli().run(["status"], {})).stdout, "Signed in to Revyl.\n");
    assert.ok(host.published.some((event) => event.channel === "sign-in-changed"));
  });

  test("device tools point the agent at the sign-in page until bb is signed in", async () => {
    const result = (await run(host, "revyl_start_device", { platform: "ios" })) as ToolResult;

    assert.equal(result.isError, true);
    assert.match(textOf(result), /\/api\/v1\/plugins\/revyl-devices\/http\/sign-in/);
    assert.equal(revyl.calls.length, 0);
  });

  test("calls rejected together share one token refresh and both succeed", async () => {
    await signIn(host, revyl);
    revyl.tools.list_apps = () => toolResult({ apps: [] });
    revyl.rejectMcpCalls = 2;

    const results = await Promise.all([run(host, "revyl_call", { tool: "list_apps" }), run(host, "revyl_call", { tool: "list_apps" })]);

    for (const result of results) assert.match(textOf(result), /"apps":\[\]/);
    assert.equal(revyl.tokenRequests.filter((form) => form.get("grant_type") === "refresh_token").length, 1);
    assert.equal((await host.cli().run(["status"], {})).stdout, "Signed in to Revyl.\n");
  });
});

describe("API key", () => {
  test("a key in bb's environment signs every call without a browser sign-in", async () => {
    process.env.REVYL_API_KEY = "env-key";

    await startDevice(host, revyl);
    const page = (await host.route("GET /sign-in")({
      redirect: (location: string) => ({ location }),
      html: (body: string, status = 200) => ({ body, status }),
    })) as { body?: string; location?: string };

    assert.deepEqual(new Set(revyl.mcpAuthorizations), new Set(["Bearer env-key"]));
    assert.equal(revyl.registrations, 0);
    assert.equal(revyl.tokenRequests.length, 0);
    const view = await host.rpc().threadDevices({ threadId: "thr_1" });
    assert.equal(view.signedIn, true);
    assert.equal(view.usesApiKey, true);
    assert.equal(page.location, undefined);
    assert.match(page.body ?? "", /API key/);
  });

  test("a key in Settings wins over the environment, and a refused key reports Revyl's reason", async () => {
    process.env.REVYL_API_KEY = "env-key";
    host.settings.apiKey = "settings-key";
    revyl.rejectedApiKey = "settings-key";

    const result = (await run(host, "revyl_tools", {})) as ToolResult;
    const status = await host.cli().run(["status"], {});

    assert.equal(result.isError, true);
    assert.match(textOf(result), /api_key_rejected/);
    assert.deepEqual(new Set(revyl.mcpAuthorizations), new Set(["Bearer settings-key"]));
    assert.equal(status.exitCode, 1);
    assert.match(status.stderr ?? "", /Revyl refused the API key: Revyl rejected this API key\. \(api_key_rejected\)/);
  });
});

describe("devices", () => {
  beforeEach(() => signIn(host, revyl));

  test("starting a device records it for the thread and returns its first screen", async () => {
    const result = (await startDevice(host, revyl)) as ToolResult;

    assert.deepEqual(revyl.calls[0], { name: "start_device_session", args: { platform: "ios", app_id: "app-1" } });
    assert.deepEqual(result.content?.at(-1), { type: "image", data: SCREEN, mimeType: "image/png" });
    const view = await host.rpc().threadDevices({ threadId: "thr_1" });
    assert.equal(view.signedIn, true);
    assert.equal(view.devices.length, 1);
    assert.equal(view.devices[0].viewerUrl, "https://app.example/sessions/session-1");
    assert.equal(view.devices[0].stoppedAt, null);
    assert.ok(host.published.some((event) => event.channel === "devices-changed" && (event.payload as { threadId: string }).threadId === "thr_1"));
    const shot = await host.rpc().screenshot({ threadId: "thr_1", sessionId: "session-1" });
    assert.equal(shot.dataUrl, `data:image/png;base64,${SCREEN}`);
    assert.deepEqual((await host.rpc().threadDevices({ threadId: "thr_2" })).devices, []);
  });

  test("an instruction waits for its running step and returns the screen afterwards", async () => {
    await startDevice(host, revyl);
    revyl.tools.device_instruction = () => toolResult({ status: "running", step_id: "step-1" });
    const polls = [toolResult({ status: "running", step_id: "step-1" }), toolResult({ status: "passed", step_id: "step-1" })];
    revyl.tools.get_device_step = () => polls.shift()!;

    const result = (await run(host, "revyl_device_instruction", { description: "Add the first bug to the cart" })) as ToolResult;

    assert.match(textOf(result), /"status":"passed"/);
    assert.equal(result.content?.at(-1)?.type, "image");
    assert.deepEqual(
      revyl.calls.filter((call) => call.name === "get_device_step").map((call) => call.args),
      [
        { session_id: "session-1", step_id: "step-1" },
        { session_id: "session-1", step_id: "step-1" },
      ],
    );
  });

  test("a step that finished keeps its verdict when the screenshot after it fails", async () => {
    await startDevice(host, revyl);
    revyl.tools.device_validation = () => toolResult({ status: "failed", step_id: "step-2" });
    revyl.tools.screenshot = () => ({ content: [{ type: "text", text: "Device is busy" }], isError: true });

    const result = (await run(host, "revyl_device_validation", { description: "The cart badge shows 1" })) as ToolResult;

    assert.notEqual(result.isError, true);
    assert.match(textOf(result), /"status":"failed"/);
    assert.match(textOf(result), /Device is busy.*revyl_screenshot/);
    assert.equal(revyl.calls.filter((call) => call.name === "device_validation").length, 1);
  });

  test("a web session starts on its Web app", async () => {
    await startDevice(host, revyl, "web");

    assert.deepEqual(revyl.calls[0], { name: "start_device_session", args: { platform: "web", app_id: "app-1" } });
    assert.equal((await host.rpc().threadDevices({ threadId: "thr_1" })).devices[0].platform, "web");
  });

  test("a persistent Mac is driven by computer actions, stops while its disk saves, and starts again from the panel", async () => {
    const starts: Record<string, unknown>[] = [];
    revyl.tools.start_device_session = (args) => {
      starts.push(args);
      const sessionId = `mac-run-${starts.length}`;
      return toolResult({ session_id: sessionId, platform: "macos", computer_url: `https://app.example/sessions/${sessionId}`, persistent: { computer_id: "computer-1", state: "running" } });
    };
    revyl.tools.computer_action = () => ({ ...toolResult({ action: "click", screen_width: 1440, screen_height: 900, message: "Clicked" }), content: [{ type: "image", data: SCREEN, mimeType: "image/png" }] });
    revyl.tools.stop_device_session = () => toolResult({ stopped: false, message: "Computer stop requested", persistent: { computer_id: "computer-1", state: "stopping" } });

    await run(host, "revyl_start_device", { platform: "macos", persistent: true, name: "build-mac" });
    const clicked = (await run(host, "revyl_computer_action", { action: "click", target: "the Finder icon" })) as ToolResult;
    const instructed = (await run(host, "revyl_device_instruction", { description: "Open Finder" })) as ToolResult;
    await host.rpc().stopDevice({ threadId: "thr_1", sessionId: "mac-run-1" });
    await host.rpc().reopenComputer({ threadId: "thr_1", sessionId: "mac-run-1" });

    assert.deepEqual(starts, [{ platform: "macos", persistent: true, name: "build-mac" }, { platform: "macos", computer_id: "computer-1" }]);
    assert.deepEqual(revyl.calls.find((call) => call.name === "computer_action")?.args, { session_id: "mac-run-1", action: "click", target: "the Finder icon" });
    assert.match(textOf(clicked), /"screen_width":1440/);
    assert.equal(clicked.content?.at(-1)?.type, "image");
    assert.equal(instructed.isError, true);
    const devices = (await host.rpc().threadDevices({ threadId: "thr_1" })).devices;
    assert.deepEqual(
      devices.map((device: { sessionId: string; computerId: string; viewerUrl: string; stoppedAt: string | null }) => [device.sessionId, device.computerId, device.viewerUrl, device.stoppedAt === null]),
      [
        ["mac-run-1", "computer-1", "https://app.example/sessions/mac-run-1", false],
        ["mac-run-2", "computer-1", "https://app.example/sessions/mac-run-2", true],
      ],
    );
    await assert.rejects(host.rpc().reopenComputer({ threadId: "thr_1", sessionId: "mac-run-1" }), /already running/);
  });

  test("a persistent Mac whose status Revyl could not read keeps its session_id as its computer_id", async () => {
    revyl.tools.start_device_session = () =>
      toolResult({ session_id: "mac-new", platform: "macos", computer_url: "https://app.example/sessions/mac-new", message: "Its computer_id is this session_id." });

    await run(host, "revyl_start_device", { platform: "macos", persistent: true });

    assert.equal((await host.rpc().threadDevices({ threadId: "thr_1" })).devices[0].computerId, "mac-new");
  });

  test("direct actions on a device go through device_action and update the device tab", async () => {
    await startDevice(host, revyl, "android");
    revyl.tools.device_action = () => ({ ...toolResult({ outcomes: [{ type: "tap", ok: true }] }), content: [{ type: "image", data: SCREEN, mimeType: "image/png" }] });
    const before = (await host.rpc().threadDevices({ threadId: "thr_1" })).devices[0].screenshotRevision;

    const result = (await run(host, "revyl_device_action", { actions: [{ type: "tap", target: "Add to cart" }] })) as ToolResult;
    const viaCall = (await run(host, "revyl_call", { tool: "device_action", arguments: {} })) as ToolResult;

    assert.deepEqual(revyl.calls.find((call) => call.name === "device_action")?.args, { session_id: "session-1", actions: [{ type: "tap", target: "Add to cart" }] });
    assert.equal(result.content?.at(-1)?.type, "image");
    assert.equal((await host.rpc().threadDevices({ threadId: "thr_1" })).devices[0].screenshotRevision, before + 1);
    assert.match(textOf(viaCall), /revyl_device_action/);
  });

  test("an accepted stop counts once Revyl reports the session ended", async () => {
    await startDevice(host, revyl);
    revyl.tools.stop_device_session = () => toolResult({ request_accepted: true, stopped: false, message: "Stop recorded." });
    revyl.tools.get_device_session = () => toolResult({ session_id: "session-1", status: "completed", ended_at: "2026-12-06T23:32:46Z" });

    const result = await run(host, "revyl_stop_device", { session_id: "session-1" });

    assert.match(textOf(result as ToolResult), /Stop recorded/);
    assert.notEqual((await host.rpc().threadDevices({ threadId: "thr_1" })).devices[0].stoppedAt, null);
  });

  test("a device stays live until Revyl confirms that it stopped", async () => {
    await startDevice(host, revyl);
    revyl.tools.stop_device_session = () => toolResult({ stopped: false, message: "Stopping" });

    const refused = (await run(host, "revyl_stop_device", { session_id: "session-1" })) as ToolResult;

    assert.equal(refused.isError, true);
    assert.equal((await host.rpc().threadDevices({ threadId: "thr_1" })).devices[0].stoppedAt, null);

    revyl.tools.stop_device_session = () => toolResult({ stopped: true, message: "Session ended" });
    assert.equal(await run(host, "revyl_stop_device", {}), "session-1: stopped");
    const [device] = (await host.rpc().threadDevices({ threadId: "thr_1" })).devices;
    assert.notEqual(device.stoppedAt, null);
    assert.equal(device.stopMessage, "Session ended");
  });

  test("devices started at the same time are all recorded", async () => {
    let count = 0;
    revyl.tools.start_device_session = (args) => toolResult({ session_id: `session-${++count}`, platform: args.platform });

    await Promise.all([run(host, "revyl_start_device", { platform: "ios" }), run(host, "revyl_start_device", { platform: "android" })]);

    const sessions = (await host.rpc().threadDevices({ threadId: "thr_1" })).devices.map((device: { sessionId: string }) => device.sessionId);
    assert.deepEqual(sessions.sort(), ["session-1", "session-2"]);
  });

  test("tools ask for session_id when several devices are live", async () => {
    await startDevice(host, revyl, "ios", "session-ios");
    await startDevice(host, revyl, "android", "session-android");

    const result = (await run(host, "revyl_screenshot", {})) as ToolResult;

    assert.equal(result.isError, true);
    assert.match(textOf(result), /session-ios \(ios\).*session-android \(android\)/);
  });

  test("archiving a thread stops only that thread's live devices", async () => {
    await startDevice(host, revyl);
    revyl.tools.stop_device_session = (args) => toolResult({ stopped: true, message: `stopped ${args.session_id}` });

    await host.event("thread.archived")({ thread: { id: "thr_other" } });
    assert.equal(revyl.calls.some((call) => call.name === "stop_device_session"), false);
    await host.event("thread.archived")({ thread: { id: "thr_1" } });

    assert.deepEqual(revyl.calls.filter((call) => call.name === "stop_device_session").map((call) => call.args), [{ session_id: "session-1" }]);
  });

  test("deleting a thread keeps a device whose stop failed, and the CLI reports it", async () => {
    await startDevice(host, revyl, "ios", "session-ios");
    await startDevice(host, revyl, "android", "session-android");
    revyl.tools.stop_device_session = (args) => toolResult({ stopped: args.session_id === "session-ios", message: "Stopping" });

    await host.event("thread.deleted")({ thread: { id: "thr_1" } });

    const kept = (await host.rpc().threadDevices({ threadId: "thr_1" })).devices;
    assert.deepEqual(kept.map((device: { sessionId: string }) => device.sessionId), ["session-android"]);
    const stop = await host.cli().run(["stop", "--thread", "thr_1"], {});
    assert.equal(stop.exitCode, 1);
    assert.match(stop.stdout ?? "", /session-android: not stopped/);
  });

  test("revyl_call sends device lifecycle tools to their dedicated tools", async () => {
    const result = (await run(host, "revyl_call", { tool: "start_device_session", arguments: { platform: "ios" } })) as ToolResult;

    assert.equal(result.isError, true);
    assert.match(textOf(result), /revyl_start_device/);
    assert.equal(revyl.calls.length, 0);
  });

  test("revyl_tools lists only model-visible tools that have no dedicated tool, and returns one tool's schema", async () => {
    const schema = { type: "object", properties: { platform: { type: "string" } }, required: ["platform"] };
    revyl.listed = [
      { name: "list_apps", description: "List apps", inputSchema: schema },
      { name: "start_device_session", description: "Start" },
      { name: "render_viewer", description: "App only", _meta: { ui: { visibility: ["app"] } } },
    ];

    assert.equal(await run(host, "revyl_tools", {}), "- list_apps: List apps");
    assert.deepEqual(JSON.parse(String(await run(host, "revyl_tools", { tool: "list_apps" }))), {
      name: "list_apps",
      description: "List apps",
      inputSchema: schema,
    });
  });
});

test("the bundled CLI dev-loop skill matches its source", () => {
  assert.equal(devLoopSkillIsStale(), false);
});
