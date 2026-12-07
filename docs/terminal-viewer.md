# View a device or computer screen in the terminal

`revyl device view --terminal` draws a running iOS or Android session's screen
inside your terminal pane and lets you drive it with the mouse and keyboard.
`revyl computer view C1 --terminal` does the same for a running Revyl computer.
Both keep running until you quit, and restore the terminal on exit.

```bash
revyl device start --platform ios
revyl device view --terminal                 # the active session
revyl device view --terminal -s 1            # another session by index or ID
revyl computer view C1 --terminal            # a computer by ID or persistent name
```

Without `--terminal`, `revyl device view` opens the session's live viewer in the
browser (or prints its link when no browser opens; `--json` prints
`session_id`, `viewer_url` and `opened`). `revyl computer view` requires
`--terminal`.

## Controls

| Input | iOS or Android session | Computer |
| --- | --- | --- |
| Click | Tap at that point | Left click at that point |
| Drag | Swipe from the press point in the drag's main direction | Drag from the press point to the release point |
| Scroll wheel | Swipe to scroll the content under the pointer | Scroll at the pointer |
| `i`, then type | Types into the focused field; Enter, Backspace, Tab and arrow keys are sent as keys | Same |
| `Esc` | Stops typing | Stops typing |
| `q` or `Ctrl+C` | Quits (`q` types a letter while typing; `Ctrl+C` always quits) | Same |

Clicks map from the pane to the device's own coordinates: iOS points,
Android pixels, or computer screenshot pixels. The mapping aims at the center
of the clicked cell and follows the frame when the device rotates or the pane
is resized. Clicks outside the drawn screen are ignored.

After `revyl device set-orientation landscape`, an Android frame is drawn wide
and clicks, drags and scrolls are turned back into the device's portrait axes,
which is how Android takes input. An iOS frame keeps the device's portrait
shape, so a landscape app shows sideways, exactly as the screenshot does.

When an iOS or Android device cannot tell which field has focus, typed text
goes to the point you last clicked, which the device taps to focus first.
The status line at the bottom shows the device, the renderer, the frame rate,
the age of the frame on screen (from its screenshot request to drawing it) and
the result of the last input.

## Rendering

`--renderer auto` (the default) asks the terminal what it supports and picks:

1. **kitty** graphics protocol: kitty, Ghostty, WezTerm and other terminals
   that answer the kitty graphics query. Full-resolution frames.
2. **iterm**: iTerm2's inline images, chosen in iTerm2 itself. Full-resolution
   frames.
3. **sixel**: terminals that report sixel support, such as foot, xterm with
   sixel enabled, and mlterm. A 216-color palette with ordered dithering.
4. **blocks**: colored half-block characters, which work in any terminal with
   truecolor or 256 colors.

Pass `--renderer kitty`, `iterm`, `sixel` or `blocks` to choose one. Inside
tmux, auto uses sixel when tmux was built with it and the terminal running tmux
draws sixel, and blocks otherwise; kitty and iTerm2 images do not pass through
tmux.

## Frame rate and size

The viewer reads frames with the same screenshot call as
`revyl device screenshot` and `revyl computer screenshot`, keeping two
requests in flight. The screenshot round trip sets the real rate, typically 1
to 4 frames per second, with frames 0.4 to 1.1 seconds old when drawn. `--fps` (1-30, default 8) caps how often it asks.

The screen is fitted to the pane without distortion and redrawn when the pane is
resized. `--max-cols` and `--max-rows` cap the size in terminal cells.

## Connection problems

The viewer reads one screenshot before it takes over the terminal, so a wrong
session or computer ID, or a session that has already ended, fails at once
with the reason. An iOS session that cannot report its screen size in points
is refused too, because iOS clicks are in points rather than screenshot pixels.

While viewing, each screenshot request gives up after 10 seconds. After 3
seconds without a new frame the status line shows `Waiting for the screen`,
and while requests fail it shows `Reconnecting` with the time and the last
error; the last frame stays on screen and frames resume on their own. After
30 seconds of failures the viewer quits with the last error. It quits at once,
naming the reason, when the session ends or the computer is stopped or no
longer accessible.

## Limits

- It needs an interactive terminal on standard input and output. Scripts and
  agents should use `revyl device screenshot` or `revyl computer screenshot`.
- `--terminal` has no JSON output.
- Web sessions are not supported; use `revyl device view` to open them in the
  browser.
- The viewer polls screenshots rather than decoding the live video stream, so
  animations look choppy.
- A click lands at the center of a terminal cell, so in a small pane one cell
  covers many device points and a small button near an edge can be missed;
  enlarge the pane or use `revyl device tap` for exact points.
- Drags on iOS are swipes that start inside the screen, so a swipe up from the
  bottom edge scrolls rather than going home; use `revyl device home`.
