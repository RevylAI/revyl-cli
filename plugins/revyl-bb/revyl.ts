import { createHash, randomBytes } from "node:crypto";

export const DEFAULT_MCP_URL = "https://backend.revyl.ai/api/v1/mcp";
const MCP_PROTOCOL_VERSION = "2025-06-18";
const DISCOVERY_TIMEOUT_MS = 15_000;
const TOOL_CALL_TIMEOUT_MS = 180_000;
const TOKEN_REFRESH_MARGIN_MS = 60_000;
const PENDING_SIGN_IN_TTL_MS = 15 * 60_000;

export interface McpContent {
  type: string;
  text?: string;
  data?: string;
  mimeType?: string;
}

export interface McpToolResult {
  content?: McpContent[];
  structuredContent?: Record<string, unknown>;
  isError?: boolean;
}

export interface McpToolSummary {
  name: string;
  description?: string;
  inputSchema?: unknown;
}

interface Tokens {
  accessToken: string;
  refreshToken?: string;
  expiresAt?: number;
}

interface Client {
  clientId: string;
  clientSecret?: string;
  redirectUri: string;
}

interface PendingSignIn {
  state: string;
  codeVerifier: string;
  redirectUri: string;
  createdAt: number;
}

interface AuthorizationServer {
  issuer: string;
  authorizationEndpoint: string;
  tokenEndpoint: string;
  registrationEndpoint?: string;
}

interface Discovery {
  resource: string;
  scope?: string;
  server: AuthorizationServer;
}

/** Everything the sign-in keeps between calls and across plugin reloads. */
export interface StoredSignIn {
  mcpUrl?: string;
  client?: Client;
  tokens?: Tokens;
  pending?: PendingSignIn;
}

export interface SignInStore {
  load(): Promise<StoredSignIn>;
  save(value: StoredSignIn): Promise<void>;
}

export class RevylSignInRequiredError extends Error {
  constructor(message = "Sign in to Revyl first.") {
    super(message);
    this.name = "RevylSignInRequiredError";
  }
}

const base64Url = (bytes: Buffer): string => bytes.toString("base64url");

export function resultText(result: McpToolResult): string | undefined {
  return result.content?.find((block) => block.type === "text")?.text;
}

/** The refusal's message and code, from Revyl's `{"detail": {"code", "message"}}` body. */
export function apiKeyRefusal(body: string): string {
  let detail: { code?: unknown; message?: unknown } | undefined;
  try {
    detail = (JSON.parse(body) as { detail?: typeof detail }).detail;
  } catch {
    detail = undefined;
  }
  if (detail && typeof detail.message === "string") {
    return typeof detail.code === "string" ? `${detail.message} (${detail.code})` : detail.message;
  }
  return body.slice(0, 300) || "no reason given";
}

async function readJson(response: Response, what: string): Promise<Record<string, unknown>> {
  const text = await response.text();
  if (!response.ok) {
    throw new Error(`${what} returned HTTP ${response.status}: ${text.slice(0, 300)}`);
  }
  try {
    return JSON.parse(text) as Record<string, unknown>;
  } catch {
    throw new Error(`${what} returned a body that is not JSON.`);
  }
}

/** The JSON-RPC message with this id from a JSON or server-sent-events body. */
export function parseRpcResponse(body: string, contentType: string, id: number): Record<string, unknown> {
  if (!contentType.includes("text/event-stream")) {
    return JSON.parse(body) as Record<string, unknown>;
  }
  for (const event of body.split(/\r?\n\r?\n/)) {
    const data = event
      .split(/\r?\n/)
      .filter((line) => line.startsWith("data:"))
      .map((line) => line.slice(5).trimStart())
      .join("\n");
    if (!data) continue;
    const message = JSON.parse(data) as Record<string, unknown>;
    if (message.id === id) return message;
  }
  throw new Error("Revyl's MCP server closed the stream without an answer.");
}

export interface RevylMcpClientOptions {
  mcpUrl: string;
  store: SignInStore;
  clientName: string;
  clientVersion: string;
  /** A Revyl API key, sent as the Bearer credential instead of the OAuth sign-in. */
  apiKey?: string;
  fetch?: typeof fetch;
  now?: () => number;
}

/**
 * A client for Revyl's hosted MCP server. With an API key it sends the key as
 * the Bearer credential; otherwise it signs in with OAuth 2.1 (dynamic client
 * registration and PKCE), as any MCP host does, and keeps the tokens in the
 * plugin's own store.
 */
export class RevylMcpClient {
  private discovery: Promise<Discovery> | undefined;
  private refreshing: Promise<string> | undefined;
  private signOuts = 0;
  private requestId = 0;
  private readonly options: RevylMcpClientOptions;

  constructor(options: RevylMcpClientOptions) {
    this.options = options;
  }

  get mcpUrl(): string {
    return this.options.mcpUrl;
  }

  private get fetch(): typeof fetch {
    return this.options.fetch ?? fetch;
  }

  private now(): number {
    return (this.options.now ?? Date.now)();
  }

  /** Stored state, dropped when it belongs to a different server URL. */
  private async load(): Promise<StoredSignIn> {
    const stored = await this.options.store.load();
    return stored.mcpUrl === this.options.mcpUrl ? stored : { mcpUrl: this.options.mcpUrl };
  }

  get apiKey(): string | undefined {
    return this.options.apiKey;
  }

  get usesApiKey(): boolean {
    return Boolean(this.options.apiKey);
  }

  async isSignedIn(): Promise<boolean> {
    return this.usesApiKey || (await this.load()).tokens !== undefined;
  }

  async signOut(): Promise<void> {
    this.signOuts += 1;
    await this.options.store.save({ mcpUrl: this.options.mcpUrl });
  }

  private discover(): Promise<Discovery> {
    this.discovery ??= this.fetchDiscovery().catch((error: unknown) => {
      this.discovery = undefined;
      throw error;
    });
    return this.discovery;
  }

  private async fetchDiscovery(): Promise<Discovery> {
    const mcpUrl = new URL(this.options.mcpUrl);
    const signal = () => AbortSignal.timeout(DISCOVERY_TIMEOUT_MS);
    const resourceMetadata = await readJson(
      await this.fetch(new URL(`/.well-known/oauth-protected-resource${mcpUrl.pathname}`, mcpUrl), { signal: signal() }),
      "Revyl's sign-in details",
    );
    const issuer = (resourceMetadata.authorization_servers as unknown[] | undefined)?.[0];
    if (typeof issuer !== "string") throw new Error("Revyl's sign-in details name no authorization server.");
    const issuerUrl = new URL(issuer);
    const issuerPath = issuerUrl.pathname.replace(/\/+$/, "");
    const candidates = [
      new URL(`/.well-known/oauth-authorization-server${issuerPath}`, issuerUrl),
      new URL(`${issuerUrl.origin}${issuerPath}/.well-known/oauth-authorization-server`),
      new URL(`${issuerUrl.origin}${issuerPath}/.well-known/openid-configuration`),
    ];
    for (const candidate of candidates) {
      const response = await this.fetch(candidate, { signal: signal() });
      if (!response.ok) continue;
      const metadata = await readJson(response, "Revyl's authorization server");
      if (typeof metadata.authorization_endpoint !== "string" || typeof metadata.token_endpoint !== "string") continue;
      const scopes = resourceMetadata.scopes_supported;
      return {
        resource: typeof resourceMetadata.resource === "string" ? resourceMetadata.resource : this.options.mcpUrl,
        scope: Array.isArray(scopes) && scopes.every((scope) => typeof scope === "string") ? scopes.join(" ") : undefined,
        server: {
          issuer: typeof metadata.issuer === "string" ? metadata.issuer : issuer,
          authorizationEndpoint: metadata.authorization_endpoint,
          tokenEndpoint: metadata.token_endpoint,
          registrationEndpoint:
            typeof metadata.registration_endpoint === "string" ? metadata.registration_endpoint : undefined,
        },
      };
    }
    throw new Error("Revyl's authorization server publishes no metadata.");
  }

  private async register(server: AuthorizationServer, redirectUri: string): Promise<Client> {
    if (!server.registrationEndpoint) throw new Error("Revyl's authorization server does not register clients.");
    const registered = await readJson(
      await this.fetch(server.registrationEndpoint, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          client_name: this.options.clientName,
          redirect_uris: [redirectUri],
          grant_types: ["authorization_code", "refresh_token"],
          response_types: ["code"],
          token_endpoint_auth_method: "none",
        }),
        signal: AbortSignal.timeout(DISCOVERY_TIMEOUT_MS),
      }),
      "Revyl's client registration",
    );
    if (typeof registered.client_id !== "string") throw new Error("Revyl's client registration returned no client id.");
    return {
      clientId: registered.client_id,
      clientSecret: typeof registered.client_secret === "string" ? registered.client_secret : undefined,
      redirectUri,
    };
  }

  /** Starts a sign-in and returns the page the person signs in on. */
  async beginSignIn(redirectUri: string): Promise<string> {
    const { resource, scope, server } = await this.discover();
    const stored = await this.load();
    const client =
      stored.client?.redirectUri === redirectUri ? stored.client : await this.register(server, redirectUri);
    const pending: PendingSignIn = {
      state: base64Url(randomBytes(24)),
      codeVerifier: base64Url(randomBytes(32)),
      redirectUri,
      createdAt: this.now(),
    };
    await this.options.store.save({ ...stored, client, pending });
    const url = new URL(server.authorizationEndpoint);
    url.search = new URLSearchParams({
      response_type: "code",
      client_id: client.clientId,
      redirect_uri: redirectUri,
      code_challenge: base64Url(createHash("sha256").update(pending.codeVerifier).digest()),
      code_challenge_method: "S256",
      state: pending.state,
      resource,
      ...(scope ? { scope } : {}),
    }).toString();
    return url.href;
  }

  /** Finishes a sign-in from the query the authorization server redirected with. */
  async completeSignIn(query: URLSearchParams): Promise<void> {
    const { resource, server } = await this.discover();
    const stored = await this.load();
    const pending = stored.pending;
    if (!pending || !stored.client || pending.state !== query.get("state")) {
      throw new Error("This sign-in link is not the one bb started. Start the sign-in again.");
    }
    if (this.now() - pending.createdAt > PENDING_SIGN_IN_TTL_MS) {
      throw new Error("This sign-in expired. Start it again.");
    }
    const error = query.get("error");
    if (error) throw new Error(`Revyl refused the sign-in: ${query.get("error_description") ?? error}`);
    const issuer = query.get("iss");
    if (issuer !== null && issuer !== server.issuer) throw new Error("The sign-in came back from an unexpected server.");
    const code = query.get("code");
    if (!code) throw new Error("The sign-in came back without a code.");
    const tokens = await this.requestTokens(server, stored.client, resource, {
      grant_type: "authorization_code",
      code,
      redirect_uri: pending.redirectUri,
      code_verifier: pending.codeVerifier,
    });
    await this.options.store.save({ mcpUrl: this.options.mcpUrl, client: stored.client, tokens });
  }

  private async requestTokens(
    server: AuthorizationServer,
    client: Client,
    resource: string,
    grant: Record<string, string>,
  ): Promise<Tokens> {
    const body = new URLSearchParams({ ...grant, client_id: client.clientId, resource });
    if (client.clientSecret) body.set("client_secret", client.clientSecret);
    const response = await this.fetch(server.tokenEndpoint, {
      method: "POST",
      headers: { "content-type": "application/x-www-form-urlencoded", accept: "application/json" },
      body,
      signal: AbortSignal.timeout(DISCOVERY_TIMEOUT_MS),
    });
    if (response.status === 400 || response.status === 401) {
      throw new RevylSignInRequiredError("Revyl no longer accepts the saved sign-in. Sign in again.");
    }
    const issued = await readJson(response, "Revyl's token endpoint");
    if (typeof issued.access_token !== "string") throw new Error("Revyl's token endpoint returned no access token.");
    return {
      accessToken: issued.access_token,
      refreshToken: typeof issued.refresh_token === "string" ? issued.refresh_token : grant.refresh_token,
      expiresAt: typeof issued.expires_in === "number" ? this.now() + issued.expires_in * 1000 : undefined,
    };
  }

  private async accessToken(forceRefresh: boolean): Promise<string> {
    if (this.options.apiKey) return this.options.apiKey;
    const stored = await this.load();
    const tokens = stored.tokens;
    if (!tokens || !stored.client) throw new RevylSignInRequiredError();
    const expiring = tokens.expiresAt !== undefined && tokens.expiresAt - TOKEN_REFRESH_MARGIN_MS <= this.now();
    if (!forceRefresh && !expiring) return tokens.accessToken;
    this.refreshing ??= this.refresh(stored, tokens).finally(() => {
      this.refreshing = undefined;
    });
    return this.refreshing;
  }

  private async refresh(stored: StoredSignIn, tokens: Tokens): Promise<string> {
    if (!tokens.refreshToken || !stored.client) {
      await this.signOut();
      throw new RevylSignInRequiredError("The Revyl sign-in expired. Sign in again.");
    }
    const signOuts = this.signOuts;
    const { resource, server } = await this.discover();
    try {
      const refreshed = await this.requestTokens(server, stored.client, resource, {
        grant_type: "refresh_token",
        refresh_token: tokens.refreshToken,
      });
      if (this.signOuts !== signOuts) throw new RevylSignInRequiredError("bb signed out of Revyl. Sign in again.");
      await this.options.store.save({ ...stored, tokens: refreshed });
      return refreshed.accessToken;
    } catch (error) {
      if (error instanceof RevylSignInRequiredError && this.signOuts === signOuts) await this.signOut();
      throw error;
    }
  }

  private async rpc(
    method: string,
    params: Record<string, unknown>,
    signal: AbortSignal | undefined,
    retried = false,
  ): Promise<Record<string, unknown>> {
    const id = ++this.requestId;
    const response = await this.fetch(this.options.mcpUrl, {
      method: "POST",
      headers: {
        accept: "application/json, text/event-stream",
        authorization: `Bearer ${await this.accessToken(retried)}`,
        "content-type": "application/json",
        "mcp-protocol-version": MCP_PROTOCOL_VERSION,
        "user-agent": `revyl-bb/${this.options.clientVersion}`,
      },
      body: JSON.stringify({ jsonrpc: "2.0", id, method, params }),
      signal: AbortSignal.any([AbortSignal.timeout(TOOL_CALL_TIMEOUT_MS), ...(signal ? [signal] : [])]),
    });
    if (this.usesApiKey && (response.status === 401 || response.status === 403)) {
      throw new Error(`Revyl refused the API key: ${apiKeyRefusal(await response.text())}`);
    }
    if (response.status === 401) {
      if (!retried) return this.rpc(method, params, signal, true);
      await this.signOut();
      throw new RevylSignInRequiredError("Revyl no longer accepts the saved sign-in. Sign in again.");
    }
    const body = await response.text();
    if (!response.ok) throw new Error(`Revyl's MCP server returned HTTP ${response.status}: ${body.slice(0, 300)}`);
    const message = parseRpcResponse(body, response.headers.get("content-type") ?? "", id);
    const error = message.error as { message?: string } | undefined;
    if (error) throw new Error(`Revyl's MCP server refused ${method}: ${error.message ?? "unknown error"}`);
    return (message.result ?? {}) as Record<string, unknown>;
  }

  async callTool(name: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<McpToolResult> {
    const result = (await this.rpc("tools/call", { name, arguments: args }, signal)) as McpToolResult;
    if (result.isError) throw new Error(resultText(result) ?? `Revyl's ${name} tool failed.`);
    return result;
  }

  /** The tools the hosted server offers the model; app-only tools are left out. */
  async listTools(signal?: AbortSignal): Promise<McpToolSummary[]> {
    const result = await this.rpc("tools/list", {}, signal);
    const tools = Array.isArray(result.tools) ? (result.tools as Record<string, unknown>[]) : [];
    return tools.flatMap((tool) => {
      const meta = tool._meta as { ui?: { visibility?: unknown } } | undefined;
      const visibility = meta?.ui?.visibility;
      if (Array.isArray(visibility) && !visibility.includes("model")) return [];
      return typeof tool.name === "string"
        ? [
            {
              name: tool.name,
              description: typeof tool.description === "string" ? tool.description : undefined,
              inputSchema: tool.inputSchema,
            },
          ]
        : [];
    });
  }
}
