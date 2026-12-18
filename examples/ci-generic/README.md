# Any CI System

Revyl's CLI works in any environment that can run a shell. Install the native binary via curl and you're done.

## The universal pattern

```bash
curl -fsSL https://revyl.com/install.sh | sh
export REVYL_API_KEY="$YOUR_SECRET"
revyl workflow run <workflow-name>
```

Exit code `0` = pass, `1` = fail. That's all your CI system needs.

A test saved on Default branch runs on the job's Git branch when automatic Git
branch detection is enabled in the app's Build branches settings and that branch
has a usable build; otherwise it uses the app's default branch. GitLab CI and
Jenkins check out a commit, so there runs and uploads use the app's default branch
unless you pass `--branch`. Explicit branches and saved build choices still apply. See
[Git branch detection](https://docs.revyl.com/builds/branches#git-branch-detection).

Set `REVYL_INSTALL_DIR=/usr/local/bin` to place the binary on PATH without shell profile sourcing (recommended for CI).

## Fire-and-forget (async)

Use `--no-wait` to queue tests and exit immediately, then check status later:

```bash
# Queue tests without blocking
revyl workflow run smoke-tests --no-wait

# Check status of the latest execution
revyl workflow status smoke-tests

# JSON output for scripting
revyl workflow status smoke-tests --json
```

This is useful when you want to:
- Unblock the CI pipeline while tests run in the background
- Check results in a separate job or step
- Trigger tests on commit without gating the build

## Build-to-test

```bash
set -e
curl -fsSL https://revyl.com/install.sh | sh
export PATH="$HOME/.revyl/bin:$PATH"
APP_ID="<your-android-app-id>"
revyl build upload --file ./app.apk --app "$APP_ID" --yes --json > build.json
BUILD_ID=$(jq -er 'select(.success == true and .count == 1) | .build.build_id | select(type == "string" and length > 0)' build.json)
revyl workflow run smoke-tests --android-app "$APP_ID" --android-build-id "$BUILD_ID"
```

Install `jq` for JSON extraction. The workflow uses the exact uploaded Android
build. A runtime app override replaces the workflow’s saved app configuration;
unspecified platforms use each test’s saved choice. To refresh shared Atlas
branches, use [branch maintenance](../branch-maintenance/).

## JSON output

Use `--json` to get structured output for downstream processing:

```bash
result=$(revyl workflow run smoke-tests --json)
echo "$result" | jq '.report_link'
```

## CI-friendly flags

See [CI-friendly flags](https://docs.revyl.com/builds/ci-builds#ci-friendly-flags).

## Environment variables

| Variable | Required | Description |
|----------|----------|-------------|
| `REVYL_API_KEY` | Yes | API key from Revyl |
| `REVYL_INSTALL_DIR` | No | Override install directory (default: `~/.revyl/bin`) |
| `REVYL_BACKEND_URL` | No | Override backend URL |

## Expo/EAS builds

Upload an Expo build URL directly. iOS gzip-compressed tar archives named `.gz`,
`.tar.gz`, or `.tgz` are converted to `.zip`; ZIP-content EAS artifacts using
these suffixes also work. The same formats work with `--file`.
See [upload existing builds](../../docs/build-uploads.md) for App Clip uploads.

```bash
set -e
curl -fsSL https://revyl.com/install.sh | sh
export PATH="$HOME/.revyl/bin:$PATH"
APP_ID="<your-ios-app-id>"
revyl build upload \
  --url "https://expo.dev/artifacts/eas/..." \
  --header "Authorization: Bearer $EXPO_TOKEN" \
  --platform ios \
  --app "$APP_ID" --yes --json > build.json
BUILD_ID=$(jq -er '.version_id | select(type == "string" and length > 0)' build.json)
revyl workflow run smoke-tests --ios-app "$APP_ID" --ios-build-id "$BUILD_ID"
```

## Platform configs

| File | CI System |
|------|-----------|
| [`screwdriver.yaml`](screwdriver.yaml) | Screwdriver |
| [`gitlab-ci.yml`](gitlab-ci.yml) | GitLab CI/CD |
| [`gitlab-ci-proof.yml`](gitlab-ci-proof.yml) | GitLab CI/CD: include [`gitlab-proof-template.yml`](gitlab-proof-template.yml) to prove each merge request and post the write-up as a note |
| [`Jenkinsfile`](Jenkinsfile) | Jenkins |
| [`circleci.yml`](circleci.yml) | CircleCI |
| [`buildkite-pipeline.yml`](buildkite-pipeline.yml) | Buildkite |

Each test pipeline follows the same flow: install CLI, (optionally) upload build, run tests, with both blocking and fire-and-forget patterns. `gitlab-ci-proof.yml` instead includes a template that proves each merge request of a repository Revyl isn't connected to, and skips one that Revyl's GitLab connection already proves; see [Prove a change without a connected repository](https://docs.revyl.com/agents/proof#prove-a-change-without-a-connected-repository).
