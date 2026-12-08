import type { StandardSchemaV1 } from "@get-bb/plugin-sdk";

/** A device a bb thread started, as the side panel shows it. */
export interface DeviceView {
  sessionId: string;
  platform: string;
  appId: string | null;
  viewerUrl: string | null;
  computerId: string | null;
  startedAt: string;
  stoppedAt: string | null;
  screenshotRevision: number;
  stopMessage: string | null;
}

export interface SignInStatus {
  signedIn: boolean;
  usesApiKey: boolean;
  signInUrl: string;
}

export interface ThreadDevicesView extends SignInStatus {
  devices: DeviceView[];
}

export const REALTIME_DEVICES_CHANGED = "devices-changed";
export const REALTIME_SIGN_IN_CHANGED = "sign-in-changed";
export const SIGN_IN_ROUTE = "/sign-in";

class InvalidInput extends Error {}

/** A Standard Schema validator from a plain check, so the plugin needs no validation library. */
function schema<Output>(parse: (value: unknown) => Output): StandardSchemaV1<unknown, Output> {
  return {
    "~standard": {
      version: 1,
      vendor: "revyl-bb",
      validate(value) {
        try {
          return { value: parse(value) };
        } catch (error) {
          return { issues: [{ message: error instanceof Error ? error.message : String(error) }] };
        }
      },
    },
  };
}

function record(value: unknown): Record<string, unknown> {
  if (typeof value !== "object" || value === null || Array.isArray(value)) throw new InvalidInput("Expected an object.");
  return value as Record<string, unknown>;
}

function nonEmptyString(value: unknown, name: string): string {
  if (typeof value !== "string" || value.length === 0 || value.length > 200) {
    throw new InvalidInput(`${name} must be a non-empty string.`);
  }
  return value;
}

const threadInput = schema((value) => ({ threadId: nonEmptyString(record(value).threadId, "threadId") }));
const sessionInput = schema((value) => {
  const input = record(value);
  return {
    threadId: nonEmptyString(input.threadId, "threadId"),
    sessionId: nonEmptyString(input.sessionId, "sessionId"),
  };
});
const nullInput = schema((value) => {
  if (value !== null && value !== undefined) throw new InvalidInput("Expected no input.");
  return null;
});
const passThrough = <Output>() => schema((value) => value as Output);

export const rpcContract = {
  threadDevices: { input: threadInput, output: passThrough<ThreadDevicesView>() },
  screenshot: { input: sessionInput, output: passThrough<{ dataUrl: string | null; revision: number }>() },
  refreshScreenshot: { input: sessionInput, output: passThrough<DeviceView>() },
  stopDevice: { input: sessionInput, output: passThrough<DeviceView>() },
  reopenComputer: { input: sessionInput, output: passThrough<{ ok: true }>() },
  signInStatus: { input: nullInput, output: passThrough<SignInStatus>() },
  signOut: { input: nullInput, output: passThrough<SignInStatus>() },
};

export type RpcContract = typeof rpcContract;
