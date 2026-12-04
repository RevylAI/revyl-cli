- **Network request failed / app can't reach a localhost backend:**
  `localhost` on the cloud device is the device, not this machine, so the app
  can't reach a backend or database gateway running here. Don't set up a
  third-party public tunnel; once the loop's session is up, run
  `revyl device tunnel <port>... -s <session-id>` in a persistent terminal,
  one port per argument (for example `revyl device tunnel 3000 8080 -s <session-id>`),
  and relaunch the app. `localhost:<port>` in the app then reaches this
  machine until you stop the tunnel. A tunnel carries TCP only; on Android, a
  localhost port must be 1024 or higher.
