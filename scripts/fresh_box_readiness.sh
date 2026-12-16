#!/usr/bin/env bash
# Fresh-box readiness check: from a stock Linux container with an empty HOME and no Revyl state,
# follow the path a coding agent takes (look up, install, sign in, start a device) and report
# whether it reaches a live iOS simulator and Android emulator with a viewer_url and a screenshot.

set -euo pipefail

SCRIPT_PATH="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
IMAGE="${REVYL_READINESS_IMAGE:-node:22-bookworm}"
NPM_PACKAGE="@revyl/cli"
INSTALL_SCRIPT_URL="https://revyl.com/install.sh"
PLATFORMS="ios,android"
OUT_DIR=""
LOCAL_BINARY=""
APPROVAL_PROBE=1
APPROVAL_PROBE_SECONDS=20
INSIDE=0

usage() {
    cat <<'EOF'
Check that a fresh Linux box gets from nothing to a live Revyl device with one human approval.

Usage:
  REVYL_API_KEY=rev_... ./scripts/fresh_box_readiness.sh [options]

Options:
  --platforms LIST         Comma-separated platforms to start (default: ios,android)
  --npm-package SPEC       npm spec an agent would install (default: @revyl/cli); a local
                           tarball path works for a package that is not published yet
  --binary PATH            Skip installation and use this linux CLI binary, such as an unreleased
                           branch built with 'make build-linux-amd64' (a plain go build is
                           refused by the backend)
  --no-approval-probe      Do not probe the blocking 'revyl auth login'
  --out DIR                Directory for results.json, summary.md, screenshots and step logs
  --image IMAGE            Container image (default: node:22-bookworm, or REVYL_READINESS_IMAGE)
  --help                   Show this help text

The box is a new container: HOME is empty, nothing Revyl-related is installed, and the only
input from the host is REVYL_API_KEY. The key stands in for the one human step, approving the
sign-in in a browser, and is withheld until that step. Every device session the check starts
is stopped before it exits. Exit status is 0 only when every check passes.

Requirements: docker and jq on the host, and REVYL_API_KEY for the organization to bill.
EOF
}

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
die() { log "FAIL: $*"; exit 2; }

while [[ $# -gt 0 ]]; do
    case "$1" in
        --platforms) PLATFORMS="$2"; shift 2 ;;
        --npm-package) NPM_PACKAGE="$2"; shift 2 ;;
        --binary) LOCAL_BINARY="$2"; shift 2 ;;
        --no-approval-probe) APPROVAL_PROBE=0; shift ;;
        --out) OUT_DIR="$2"; shift 2 ;;
        --image) IMAGE="$2"; shift 2 ;;
        --inside) INSIDE=1; shift ;;
        --help|-h) usage; exit 0 ;;
        *) die "unknown argument: $1" ;;
    esac
done

if [[ "$INSIDE" -eq 1 ]]; then
    OUT=/out
    mkdir -p "$OUT/steps"
    : >"$OUT/steps.jsonl"
    : >"$OUT/checks.jsonl"
    : >"$OUT/sessions.txt"
    STANDIN_API_KEY="${REVYL_API_KEY:-}"
    unset REVYL_API_KEY
    BOX_START=$(date +%s.%N)
    STEP_NO=0
    LAST_OUT=""
    STARTED_INDEXES=()

    elapsed() { awk -v a="$1" -v b="$(date +%s.%N)" 'BEGIN { printf "%.1f", b - a }'; }
    json_str() { node -e 'process.stdout.write(JSON.stringify(process.argv[1]))' "$1"; }
    json_field() {
        node -e '
            let d = ""; process.stdin.on("data", c => d += c).on("end", () => {
                let v; try { v = JSON.parse(d.slice(d.indexOf("{"))); } catch { v = undefined; }
                for (const k of process.argv[1].split(".")) v = v == null ? undefined : v[k];
                process.stdout.write(v == null ? "" : String(v));
            });' "$1" <"$2"
    }
    last_step_field() { tail -n1 "$OUT/steps.jsonl" | json_field "$1" /dev/stdin; }

    record() {
        printf '{"n":%s,"name":%s,"actor":%s,"command":%s,"exit":%s,"seconds":%s,"t_since_box_start":%s,"note":%s}\n' \
            "$STEP_NO" "$(json_str "$1")" "$(json_str "$2")" "$(json_str "$3")" "$4" "$5" \
            "$(elapsed "$BOX_START")" "$(json_str "${6:-}")" >>"$OUT/steps.jsonl"
    }

    check() {
        printf '{"check":%s,"pass":%s,"detail":%s}\n' "$(json_str "$1")" "$2" "$(json_str "$3")" >>"$OUT/checks.jsonl"
        log "CHECK $1: $([[ "$2" == true ]] && echo pass || echo FAIL) - $3"
    }

    agent() {
        local name="$1" command="$2" t0 rc=0
        STEP_NO=$((STEP_NO + 1))
        LAST_OUT="$OUT/steps/$(printf '%02d' "$STEP_NO")-$name"
        log "AGENT \$ $command"
        t0=$(date +%s.%N)
        bash -c "$command" >"$LAST_OUT.out" 2>"$LAST_OUT.err" </dev/null || rc=$?
        record "$name" agent "$command" "$rc" "$(elapsed "$t0")"
        return "$rc"
    }

    human() {
        STEP_NO=$((STEP_NO + 1))
        log "HUMAN: $2 (stand-in: $3)"
        record "$1" human "$2" 0 0 "stand-in: $3"
    }

    forget_session() {
        local kept=() i
        for i in "${STARTED_INDEXES[@]}"; do [[ "$i" == "$1" ]] || kept+=("$i"); done
        STARTED_INDEXES=("${kept[@]}")
    }

    stop_started_sessions() {
        local idx
        [[ ${#STARTED_INDEXES[@]} -gt 0 ]] || return 0
        for idx in "${STARTED_INDEXES[@]}"; do
            log "Cleanup: stopping session index $idx"
            revyl device stop -s "$idx" --json >/dev/null 2>&1 || true
        done
        revyl device stop --all --json >/dev/null 2>&1 || true
        STARTED_INDEXES=()
    }
    trap stop_started_sessions EXIT
    trap 'exit 130' INT TERM

    record box agent "fresh container: $(. /etc/os-release && echo "$PRETTY_NAME"), node $(node --version), npm $(npm --version); HOME=$HOME holds: $(ls -A "$HOME" | tr '\n' ' ')" 0 0

    INSTALL_METHOD=""
    if [[ -n "${LOCAL_BINARY_IN_BOX:-}" ]]; then
        install -m 0755 "$LOCAL_BINARY_IN_BOX" /usr/local/bin/revyl
        INSTALL_METHOD="local-binary"
        record install-local-binary setup "(provided with --binary)" 0 0
    else
        if agent npm-view "npm view $NPM_PACKAGE name version"; then
            check npm_package_found true "npm view $NPM_PACKAGE: $(tr '\n' ' ' <"$LAST_OUT.out")"
        else
            check npm_package_found false "npm view $NPM_PACKAGE: $(grep -m1 -o 'E[0-9][0-9][0-9][^.]*' "$LAST_OUT.err" || echo error)"
        fi
        if agent npm-install "npm install --global $NPM_PACKAGE" && agent which-revyl "command -v revyl"; then
            INSTALL_METHOD="npm"
            check npm_install true "npm install --global $NPM_PACKAGE put revyl on PATH"
        else
            check npm_install false "npm install --global $NPM_PACKAGE did not give a revyl command"
            agent install-script "curl -fsSL $INSTALL_SCRIPT_URL | sh" || die "install script failed; see $LAST_OUT.err"
            INSTALL_METHOD="install-script"
            if agent which-revyl-after-script "command -v revyl"; then
                check on_path_after_install true "revyl is on PATH in a new non-interactive shell"
            else
                check on_path_after_install false "revyl is not on PATH in a new non-interactive shell; the agent has to export PATH itself"
                agent export-path 'export PATH="$HOME/.revyl/bin:$PATH" && command -v revyl' || die "revyl not found after install"
                export PATH="$HOME/.revyl/bin:$PATH"
            fi
        fi
    fi
    agent version "revyl version" || die "revyl version failed"
    CLI_VERSION="$(grep -m1 -o '[0-9]\+\.[0-9]\+\.[0-9]\+' "$LAST_OUT.out" || true)"

    agent help "revyl --help" || true
    agent auth-status-signed-out "revyl auth status --json" || true
    if grep -qi 'auth login' "$LAST_OUT.out" "$LAST_OUT.err"; then
        check signed_out_names_next_step true "signed-out 'revyl auth status --json' names 'revyl auth login'"
    else
        check signed_out_names_next_step false "signed-out 'revyl auth status --json' does not name the sign-in command: $(tr -s ' \n' ' ' <"$LAST_OUT.out" | head -c 200)"
    fi

    if grep -q -- '--no-wait' <<<"$(revyl auth login --help 2>/dev/null)"; then
        agent auth-login-no-wait "revyl auth login --no-wait --json" || true
        APPROVAL_URL_RETURNED=false
        if [[ "$(last_step_field exit)" == 0 ]] && grep -q 'https://' "$LAST_OUT.out"; then APPROVAL_URL_RETURNED=true; fi
        check approval_non_blocking "$APPROVAL_URL_RETURNED" "'revyl auth login --no-wait --json' exited and returned an approval link on stdout"
    elif [[ "$APPROVAL_PROBE" -eq 1 ]]; then
        agent auth-login-blocking "timeout $APPROVAL_PROBE_SECONDS_IN_BOX revyl auth login" || true
        LOGIN_RC="$(last_step_field exit)"
        URL_SEEN=false
        if grep -q 'https://' "$LAST_OUT.out" "$LAST_OUT.err"; then URL_SEEN=true; fi
        check approval_non_blocking false "'revyl auth login' has no --no-wait; still waiting after ${APPROVAL_PROBE_SECONDS_IN_BOX}s: $([[ "$LOGIN_RC" == 124 ]] && echo yes || echo "no, exit $LOGIN_RC"); approval link printed while waiting: $URL_SEEN"
    else
        check approval_non_blocking false "'revyl auth login' has no --no-wait (blocking probe skipped)"
    fi
    sed -i -E 's/(code=)[A-Za-z0-9_-]+/\1REDACTED/g; s/(Code: ).*/\1REDACTED/; s/("(device_code|user_code)": *")[^"]*/\1REDACTED/g' "$LAST_OUT.out" "$LAST_OUT.err" 2>/dev/null || true
    human approve-in-browser "open the approval link, sign in or sign up, confirm the code, approve" "REVYL_API_KEY"
    [[ -n "$STANDIN_API_KEY" ]] || die "REVYL_API_KEY is required as the approval stand-in"
    export REVYL_API_KEY="$STANDIN_API_KEY"
    agent auth-status "revyl auth status --json" || true
    if [[ "$(json_field authenticated "$LAST_OUT.out")" == "true" ]]; then
        check authenticated true "revyl auth status reports authenticated after the approval stand-in"
    else
        check authenticated false "revyl auth status is not authenticated with the stand-in key"
        exit 1
    fi

    FIRST_VIEWER_T=""
    IFS=',' read -r -a PLATFORM_LIST <<<"$PLATFORMS_IN_BOX"
    for platform in "${PLATFORM_LIST[@]}"; do
        if ! agent "device-start-$platform" "revyl device start --platform $platform --no-open --json"; then
            check "${platform}_viewer_url" false "device start failed: $(tail -n3 "$LAST_OUT.err" | tr '\n' ' ')"
            continue
        fi
        start_out="$LAST_OUT.out"
        t_viewer="$(last_step_field t_since_box_start)"
        idx="$(json_field index "$start_out")"
        session_id="$(json_field session_id "$start_out")"
        viewer_url="$(json_field viewer_url "$start_out")"
        [[ -n "$idx" ]] && STARTED_INDEXES+=("$idx")
        printf '%s %s %s\n' "$platform" "$idx" "$session_id" >>"$OUT/sessions.txt"
        if [[ -n "$viewer_url" ]]; then
            [[ -n "$FIRST_VIEWER_T" ]] || FIRST_VIEWER_T="$t_viewer"
            check "${platform}_viewer_url" true "viewer_url ${t_viewer}s after the box started"
        else
            check "${platform}_viewer_url" false "device start returned no viewer_url"
        fi

        shot="$OUT/$platform.png"
        if agent "screenshot-$platform" "revyl device screenshot -s $idx --out $shot --json" \
            && [[ "$(head -c 8 "$shot" | od -An -tx1 | tr -d ' \n')" == "89504e470d0a1a0a" ]]; then
            check "${platform}_screenshot" true "$(stat -c %s "$shot")-byte PNG"
        else
            check "${platform}_screenshot" false "no PNG screenshot"
        fi

        if agent "device-stop-$platform" "revyl device stop -s $idx --json"; then
            forget_session "$idx"
            check "${platform}_stopped" true "session stopped"
        else
            check "${platform}_stopped" false "stop failed; cleanup retries it"
        fi
    done
    stop_started_sessions
    agent device-list-after "revyl device list --json" || true

    printf '{"install_method":%s,"cli_version":%s,"first_viewer_url_s":%s,"box_seconds":%s}\n' \
        "$(json_str "$INSTALL_METHOD")" "$(json_str "$CLI_VERSION")" "${FIRST_VIEWER_T:-null}" "$(elapsed "$BOX_START")" >"$OUT/box.json"
    exit 0
fi

command -v docker >/dev/null || die "docker is required"
command -v jq >/dev/null || die "jq is required"
[[ -n "${REVYL_API_KEY:-}" ]] || die "REVYL_API_KEY is required"
[[ "${REVYL_BACKEND_URL:-https://backend.revyl.ai}" == "https://backend.revyl.ai" ]] || die "the readiness check runs against production only"

OUT_DIR="${OUT_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/revyl-fresh-box-XXXXXX")}"
mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
CONTAINER="revyl-fresh-box-$$"

DOCKER_ARGS=(--rm --init --name "$CONTAINER" -e REVYL_API_KEY -e HOME=/root -e NO_COLOR=1
    -e "PLATFORMS_IN_BOX=$PLATFORMS" -e "APPROVAL_PROBE_SECONDS_IN_BOX=$APPROVAL_PROBE_SECONDS"
    -v "$SCRIPT_PATH:/readiness.sh:ro" -v "$OUT_DIR:/out")
if [[ -n "$LOCAL_BINARY" ]]; then
    DOCKER_ARGS+=(-v "$(cd "$(dirname "$LOCAL_BINARY")" && pwd)/$(basename "$LOCAL_BINARY"):/revyl-local:ro" -e LOCAL_BINARY_IN_BOX=/revyl-local)
fi
if [[ -f "$NPM_PACKAGE" ]]; then
    DOCKER_ARGS+=(-v "$(cd "$(dirname "$NPM_PACKAGE")" && pwd)/$(basename "$NPM_PACKAGE"):/pkg/$(basename "$NPM_PACKAGE"):ro")
    NPM_PACKAGE="/pkg/$(basename "$NPM_PACKAGE")"
fi
INSIDE_ARGS=(--inside --npm-package "$NPM_PACKAGE")
[[ "$APPROVAL_PROBE" -eq 1 ]] || INSIDE_ARGS+=(--no-approval-probe)

stop_container() { docker stop -t 90 "$CONTAINER" >/dev/null 2>&1 || true; }
trap stop_container INT TERM

log "Pulling $IMAGE (not timed)"
docker pull -q "$IMAGE" >/dev/null
log "Starting a fresh box; results go to $OUT_DIR"
RC=0
docker run "${DOCKER_ARGS[@]}" "$IMAGE" \
    bash -c 'bash /readiness.sh "$@"; rc=$?; chown -R '"$(id -u):$(id -g)"' /out; exit $rc' _ "${INSIDE_ARGS[@]}" || RC=$?

[[ -s "$OUT_DIR/steps.jsonl" ]] || die "the box produced no step log (exit $RC)"
[[ -s "$OUT_DIR/box.json" ]] || echo '{}' >"$OUT_DIR/box.json"

jq -n \
    --slurpfile steps "$OUT_DIR/steps.jsonl" \
    --slurpfile checks "$OUT_DIR/checks.jsonl" \
    --slurpfile box "$OUT_DIR/box.json" \
    --arg image "$IMAGE" --arg platforms "$PLATFORMS" --arg npm "$NPM_PACKAGE" --argjson box_exit "$RC" \
    --arg run_at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '
    ($box[0]) as $b
    | ($steps | map(select(.actor == "agent" and .name != "box"))) as $agent
    | ($platforms | split(",")) as $want
    | def passed($name): $checks | any(.check == $name and .pass);
    {
        run_at: $run_at, image: $image, npm_package: $npm, platforms: $want, box_exit: $box_exit,
        ready: ($box_exit == 0 and ($checks | length) > 0 and ($checks | all(.pass))),
        devices_reachable: ($want | all(passed(. + "_viewer_url") and passed(. + "_screenshot"))),
        all_sessions_stopped: ($steps | map(select((.name | startswith("device-start-")) and .exit == 0) | .name | ltrimstr("device-start-")) | all(passed(. + "_stopped"))),
        install_method: $b.install_method, cli_version: $b.cli_version,
        first_viewer_url_seconds: $b.first_viewer_url_s,
        approval_wait_seconds: ($steps | map(select(.name | startswith("auth-login")) | .seconds) | add // 0),
        box_seconds: $b.box_seconds,
        agent_commands: ($agent | length), agent_commands_failed: ($agent | map(select(.exit != 0)) | length),
        human_steps: ($steps | map(select(.actor == "human") | {command, note})),
        checks: $checks, steps: $steps
    }' >"$OUT_DIR/results.json"

jq -r '"# Fresh-box readiness, \(.run_at)\n",
    "- Ready (every check passed): **\(.ready)**",
    "- Live devices reached: **\(.devices_reachable)**; every session stopped: \(.all_sessions_stopped)",
    "- Empty box to first viewer_url: **\(if .first_viewer_url_seconds then ((.first_viewer_url_seconds - .approval_wait_seconds) * 10 | round / 10) else "n/a" end) s** of agent work plus the human approval (wall clock \(.first_viewer_url_seconds // "n/a") s, of which the login waited \(.approval_wait_seconds) s)",
    "- Install: \(.install_method // "none") (an agent tries \(.npm_package) on npm first); CLI \(.cli_version // "unknown")",
    "- Agent commands: \(.agent_commands) (\(.agent_commands_failed) failed); human steps: \(.human_steps | length)",
    "- Image: \(.image)\n",
    "| Check | Result | Detail |", "|---|---|---|",
    (.checks[] | "| \(.check) | \(if .pass then "pass" else "FAIL" end) | \(.detail | gsub("\\|"; "/")) |"),
    "\n| # | Actor | Command | Exit | Seconds | At (s) |", "|---|---|---|---|---|---|",
    (.steps[] | "| \(.n) | \(.actor) | \u0060\(.command | gsub("\\|"; "\\|"))\u0060 | \(.exit) | \(.seconds) | \(.t_since_box_start) |")' \
    "$OUT_DIR/results.json" >"$OUT_DIR/summary.md"

cat "$OUT_DIR/summary.md"
if ! jq -e '.all_sessions_stopped' "$OUT_DIR/results.json" >/dev/null && [[ -s "$OUT_DIR/sessions.txt" ]]; then
    log "WARNING: a session may still be running; stop it with 'revyl device stop --session-id <id>' (ids in $OUT_DIR/sessions.txt)"
fi
log "Results: $OUT_DIR/results.json"
jq -e '.ready' "$OUT_DIR/results.json" >/dev/null
