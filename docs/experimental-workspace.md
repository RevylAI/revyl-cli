# Embedded workspace

The embedded Atlas and device workspace is served by Revyl's hosted MCP server
through its `open_revyl_workspace` tool. `revyl mcp serve` relays to that
server, and offers the tool only with the `--experimental-workspace` flag, as
the local server did, so older configurations such as
`revyl mcp serve --tool-profile core --experimental-workspace` keep working.
For MCP client installation, see
[MCP Setup](https://docs.revyl.com/agents/mcp).

In a compatible MCP Apps host, `open_revyl_workspace` opens Atlas by default.
Its optional inputs are `view` (`atlas` or `device`), `app_id` (a UUID for
Atlas), and `session_id` (a UUID for the device view). The tool starts
nothing: a device view without an ID opens Sessions and does not provision a
device.

The bridge consumes ChatGPT's `openai/deepLink` host context on initialization
and subsequent `ui/notifications/host-context-changed` notifications. A selected
deep link takes precedence over the launcher's default Atlas result and can
navigate an existing panel, including after manual navigation. Only the same
allowlisted Atlas/session paths are accepted; query strings, fragments,
external URLs, and malformed IDs remain rejected. An unrelated host-context
update does not navigate the frame.

The frame shows the frontend's chromeless copy of each allowlisted page, at the
same path under `/workspace`, which is the only prefix the frontend lets a host
frame. Tool results, deep links, and **Open in browser** keep naming the normal
dashboard page. When the framed page reports it is ready, the bridge sends it
the host's `light` or `dark` theme, and again whenever the host changes it; a
host that names no theme leaves the page following the system. A link the
framed page cannot show, such as another dashboard page or an external site, is
passed to the host through `ui/open-link`, because the host sandboxes the frame
without pop-ups; only web URLs without credentials are forwarded, and plain
HTTP only for the configured origin. The framed page is told when the host
refuses a link or does not answer within ten seconds.

If the host initializes the bridge and then sends no tool input, result, or
deep link for 20 seconds, the bridge offers **Open in browser** instead of
staying on its loading line. A result that arrives later still renders. Once
the host reports a tool call under way the bridge waits for its result without
a limit, since a device takes as long to start as it takes. If the host then
cancels that call while nothing is shown, the bridge says so and offers **Open
in browser**.

Inside a host the frontend's sign-in cookie is third-party and may not be
sent, so the hosted server signs the frame in. The bridge answers the framed
page's request for a session by calling
`create_revyl_workspace_session_ticket`, a tool only the page can call, and
passes the one-time ticket from the result's `_meta` to the page. It waits up
to a minute for that call, because a host may first ask the person to approve
it, as Cursor does. A framed page cannot show the sign-in pages, so when no
ticket arrives and its own sign-in does not hold, it shows a panel offering
**Open in browser** and **Try again** instead, and a session that expires
inside the frame signs out in place. If the host also announces that call's
result as a tool result, the bridge ignores it rather than treating it as a
workspace to show.

The frame fills the entire panel without a wrapper navigation bar or persistent
status line. A host that shows the panel inline and gives it only a maximum
height, as Cursor and Grok do, sizes the panel to its content; the bridge then
sets its page to 720 pixels, or the maximum when that is lower, and reports
that height with `ui/notifications/size-changed`. A fullscreen panel or one of
fixed height is filled as it is. A minimal centered loading state remains until the first tool
result, so device startup does not first load Atlas. Navigate using the embedded
Revyl page; repeated tool results preserve its current frame.

A device session that has ended plays its recording in the frame, on the same
player as the session report, beside a short summary and **Open in Revyl**.
The framed page fetches the recording's short-lived signed URL itself, so it
never appears in a tool result, and its own content policy governs the
recording; the host's CSP metadata still names only the frontend origin. While
the recording is being saved the page checks again every five seconds for up
to five minutes, then offers **Check again**. A session without a recording,
such as one that failed before its device streamed, says why.

Initialization failure or timeout, tool errors, failed device startup, missing
viewer URLs, and rejected URLs replace the frame with a centered failure state.
Its **Open in browser** button asks the host to open a validated URL through
`ui/open-link`, never a raw popup. The fallback uses the last validated workspace
URL, or Atlas before one is available; failed device starts and missing device
viewer URLs fall back to Sessions. Rejected URLs are never used as fallbacks.
A subsequent valid result restores the full-panel frame.

The frame loads only Revyl's frontend; tool inputs cannot choose arbitrary
URLs, and no API keys or sign-in tokens are embedded in the page. The host must
support nested frames, and the frontend must permit that host to embed it. The
wrapper cannot inspect a cross-origin page's sign-in or load state. If browser
cookie or framing restrictions block that page after a valid tool result, use
the normal authenticated Atlas or session URL from the tool result. Fullscreen
is preferred, with inline supported.
