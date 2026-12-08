import { useCallback, useEffect, useRef, useState } from "react";
import {
  definePluginApp,
  experimental_useAppPanel,
  useBbContext,
  useBbNavigate,
  useRealtime,
  useRpc,
} from "@get-bb/plugin-sdk/app";
import "./app.css";
import {
  REALTIME_DEVICES_CHANGED,
  REALTIME_SIGN_IN_CHANGED,
  type DeviceView,
  type RpcContract,
  type SignInStatus,
  type ThreadDevicesView,
} from "./contract.ts";

const DEVICE_TAB = { id: "device", context: { kind: "thread" }, availability: "fixed" } as const;
const FOLLOW_INTERVAL_MS = 4_000;

const platformLabel = (platform: string): string =>
  ({ ios: "iOS", android: "Android", web: "Web", macos: "Mac" } as Record<string, string>)[platform] ?? platform;
const errorMessage = (error: unknown): string => (error instanceof Error ? error.message : String(error));

function useThreadDevices(threadId: string | null): ThreadDevicesView | null {
  const rpc = useRpc<RpcContract>();
  const [state, setState] = useState<ThreadDevicesView | null>(null);
  const load = useCallback(() => {
    if (!threadId) return;
    rpc.call("threadDevices", { threadId }).then(setState, () => setState(null));
  }, [rpc, threadId]);
  useEffect(load, [load]);
  useRealtime(REALTIME_DEVICES_CHANGED, (payload) => {
    if ((payload as { threadId?: string } | null)?.threadId === threadId) load();
  });
  useRealtime(REALTIME_SIGN_IN_CHANGED, load);
  return state;
}

function SignInPrompt({ signInUrl }: { signInUrl: string }) {
  const navigate = useBbNavigate();
  return (
    <div className="revyl-bb-notice">
      <p>Sign in to Revyl so this thread's agent can start cloud devices.</p>
      <button className="revyl-bb-button" type="button" onClick={() => navigate.openUrl(signInUrl)}>
        Sign in to Revyl
      </button>
    </div>
  );
}

function DeviceCard({ threadId, device, canReopen }: { threadId: string; device: DeviceView; canReopen: boolean }) {
  const rpc = useRpc<RpcContract>();
  const navigate = useBbNavigate();
  const [image, setImage] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [follow, setFollow] = useState(false);
  const [watching, setWatching] = useState(false);
  const live = device.stoppedAt === null;
  const refreshing = useRef(false);

  useEffect(() => {
    let cancelled = false;
    rpc.call("screenshot", { threadId, sessionId: device.sessionId }).then(
      (shot) => !cancelled && setImage(shot.dataUrl),
      (reason: unknown) => !cancelled && setError(errorMessage(reason)),
    );
    return () => {
      cancelled = true;
    };
  }, [rpc, threadId, device.sessionId, device.screenshotRevision]);

  const refresh = useCallback(async () => {
    if (refreshing.current) return;
    refreshing.current = true;
    try {
      await rpc.call("refreshScreenshot", { threadId, sessionId: device.sessionId });
      setError(null);
    } catch (reason) {
      setError(errorMessage(reason));
      setFollow(false);
    } finally {
      refreshing.current = false;
    }
  }, [rpc, threadId, device.sessionId]);

  useEffect(() => {
    if (!follow || !live) return;
    const timer = setInterval(() => void refresh(), FOLLOW_INTERVAL_MS);
    return () => clearInterval(timer);
  }, [follow, live, refresh]);

  async function act(method: "stopDevice" | "reopenComputer") {
    setBusy(true);
    try {
      await rpc.call(method, { threadId, sessionId: device.sessionId });
      setError(null);
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="revyl-bb-card" aria-label={`${platformLabel(device.platform)} device`}>
      <header className="revyl-bb-card-header">
        <span className="revyl-bb-title">
          <span className={live ? "revyl-bb-dot revyl-bb-dot-live" : "revyl-bb-dot"} aria-hidden="true" />
          {platformLabel(device.platform)} {live ? "live" : "stopped"}
          {device.computerId ? <span className="revyl-bb-muted"> · persistent</span> : null}
        </span>
        <span className="revyl-bb-actions">
          {live && device.viewerUrl ? (
            <>
              <button className="revyl-bb-button" type="button" aria-pressed={watching} onClick={() => setWatching(!watching)}>
                {watching ? "Show screenshot" : "Watch here"}
              </button>
              <button className="revyl-bb-button" type="button" onClick={() => navigate.openUrl(device.viewerUrl!)}>
                Open viewer
              </button>
            </>
          ) : null}
          {live ? (
            <>
              <button className="revyl-bb-button" type="button" aria-pressed={follow} onClick={() => setFollow(!follow)}>
                {follow ? "Following" : "Follow"}
              </button>
              <button className="revyl-bb-button" type="button" onClick={() => void refresh()}>
                Refresh
              </button>
              <button className="revyl-bb-button revyl-bb-danger" type="button" disabled={busy} onClick={() => void act("stopDevice")}>
                Stop
              </button>
            </>
          ) : canReopen ? (
            <button className="revyl-bb-button" type="button" disabled={busy} onClick={() => void act("reopenComputer")}>
              {busy ? "Starting" : "Start again"}
            </button>
          ) : null}
        </span>
      </header>
      {watching && live && device.viewerUrl ? (
        <iframe
          className="revyl-bb-viewer"
          src={device.viewerUrl}
          title={`Live ${platformLabel(device.platform)} device`}
          allow="clipboard-read; clipboard-write; fullscreen"
        />
      ) : image ? (
        <img className="revyl-bb-screen" src={image} alt={`Latest screen of the ${platformLabel(device.platform)} device`} />
      ) : (
        <p className="revyl-bb-muted">{live ? "Waiting for the first screenshot." : "No screenshot."}</p>
      )}
      {!live && device.stopMessage ? <p className="revyl-bb-muted">{device.stopMessage}</p> : null}
      {error ? <p className="revyl-bb-error" role="alert">{error}</p> : null}
    </section>
  );
}

function DeviceTab({ threadId }: { threadId: string }) {
  const state = useThreadDevices(threadId);
  if (!state) return <p className="revyl-bb-muted">Loading Revyl devices.</p>;
  const devices = [...state.devices].sort(
    (a, b) => Number(a.stoppedAt !== null) - Number(b.stoppedAt !== null) || b.startedAt.localeCompare(a.startedAt),
  );
  return (
    <div className="revyl-bb-tab">
      {state.signedIn ? null : <SignInPrompt signInUrl={state.signInUrl} />}
      {devices.length === 0 ? (
        <p className="revyl-bb-muted">No Revyl device yet. Ask the agent to start one.</p>
      ) : (
        devices.map((device) => (
          <DeviceCard
            key={device.sessionId}
            threadId={threadId}
            device={device}
            canReopen={device.computerId !== null && devices.find((other) => other.computerId === device.computerId) === device}
          />
        ))
      )}
    </div>
  );
}

function useHasDevices({ threadId }: { threadId: string }): boolean {
  return (useThreadDevices(threadId)?.devices.length ?? 0) > 0;
}

function LiveDevicesBanner() {
  const { threadId } = useBbContext();
  const state = useThreadDevices(threadId);
  const panel = experimental_useAppPanel();
  const opened = useRef(new Set<string>());
  const live = state?.devices.filter((device) => device.stoppedAt === null) ?? [];

  useEffect(() => {
    const fresh = live.filter((device) => !opened.current.has(device.sessionId));
    for (const device of fresh) opened.current.add(device.sessionId);
    if (fresh.length > 0) panel.openTab({ tab: DEVICE_TAB });
  }, [live.map((device) => device.sessionId).join(","), panel]);

  if (live.length === 0) return null;
  return (
    <div className="revyl-bb-banner">
      <span className="revyl-bb-title">
        <span className="revyl-bb-dot revyl-bb-dot-live" aria-hidden="true" />
        Revyl: {live.map((device) => platformLabel(device.platform)).join(", ")} live
      </span>
      <button className="revyl-bb-button" type="button" onClick={() => panel.openTab({ tab: DEVICE_TAB })}>
        Show device
      </button>
    </div>
  );
}

function SettingsSection() {
  const rpc = useRpc<RpcContract>();
  const navigate = useBbNavigate();
  const [state, setState] = useState<SignInStatus | null>(null);
  const load = useCallback(() => {
    rpc.call("signInStatus").then(setState, () => setState(null));
  }, [rpc]);
  useEffect(load, [load]);
  useRealtime(REALTIME_SIGN_IN_CHANGED, load);
  if (!state) return null;
  return (
    <div className="revyl-bb-notice">
      <p>
        {state.usesApiKey
          ? "bb signs in to Revyl with an API key. Clear the key above to use the browser sign-in."
          : state.signedIn
            ? "bb is signed in to Revyl."
            : "bb is not signed in to Revyl. Sign in with the browser, or set a Revyl API key above for a remote or headless bb."}
      </p>
      {state.usesApiKey ? null : state.signedIn ? (
        <button className="revyl-bb-button" type="button" onClick={() => void rpc.call("signOut").then(setState)}>
          Sign out
        </button>
      ) : (
        <button className="revyl-bb-button" type="button" onClick={() => navigate.openUrl(state.signInUrl)}>
          Sign in to Revyl
        </button>
      )}
    </div>
  );
}

export default definePluginApp((app) => {
  app.slots.experimental_tab({
    ...DEVICE_TAB,
    title: "Revyl device",
    icon: "Smartphone",
    layout: "padded",
    component: DeviceTab,
    useVisible: useHasDevices,
  });
  app.composer.customize({
    id: "revyl-devices",
    scopes: ["thread"],
    banners: [{ id: "live-devices", chrome: "bare", component: LiveDevicesBanner }],
  });
  app.slots.settingsSection({
    id: "revyl",
    title: "Revyl",
    description: "The Revyl account this bb uses for cloud devices.",
    component: SettingsSection,
  });
});
