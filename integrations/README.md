# Revyl integrations

The one source of what Revyl's agent plugins and connectors ship.
`make -C revyl-cli sync-skills` writes every package from it, and
`make -C revyl-cli check-skills` fails when a committed copy drifts. Agent
rules for this folder are in `revyl-cli/AGENTS.md`.

- `skills/`: each skill more than one package ships, and `skills.yaml`, which
  maps each to its outputs.
- `packages.yaml`: what every package shares (name, description, keywords,
  hosted MCP server and sign-in, docs and privacy links, icon) and one entry
  per package.
- `packages/`: the README and hosted-server connection templates, and
  `formats/<format>/`, one manifest template per plugin format.
- `brand/`: the icons.

## Add a new integration

1. Add an entry to `packages.yaml`:

   ```yaml
   - name: Example IDE # the host name its README uses
     to: plugins/revyl-example # its folder under revyl-cli/
     format: claude # a manifest format in packages/formats/
     host: mcp # the skills.yaml host its skills render for
     icon: assets/icon.svg
     mcp: {path: .mcp.json, server: revyl-workspace, type: http, client: example_plugin}
     skills: [revyl-workspace]
   ```

   `client` is the `X-Revyl-Client` header the connection sends, for hosts
   that send configured headers. Use a value the hosted server's
   `install_source` allowlist in
   `cognisim_backend/app/services/mcp/client_identity.py` names, or add one
   there first; never rename one.

   A host whose manifest matches no format needs one template in
   `packages/formats/<format>/`, at the manifest's path in the package.

2. Run `make -C revyl-cli sync-skills`. Its skills, and any file the
   repository's `.gitignore` covers, are written at release rather than
   committed.
3. For staging to bump and publish its version, add its manifest to
   `MANIFESTS` in `.github/scripts/bump_release_versions.py` and to
   `version_paths` in `.github/scripts/persist_release_versions.sh`. The
   generator keeps the version already in a manifest, starting at 0.1.0.
4. Validate it with the host's own CLI, such as
   `claude plugin validate --strict` or `agy plugin validate --strict`.
