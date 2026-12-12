#!/usr/bin/env bash
set -euo pipefail

# The trusted Worker and Control Plane keep the test host network so they can
# reach the dedicated PostgreSQL instance. Each Workload still receives its own
# Network Policy none namespace from the real Sandbox Supervisor.
repository_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
source "$repository_root/tests/run-worker-demo-linux.sh"
suite=acceptance
if [[ $# == 1 && ( "$1" == --agent-demo || "$1" == --agent-browser ) ]]; then
  suite="${1#--}"
  test_selector='^TestAgentConsoleDemo$'
  required_tests=(TestAgentConsoleDemo)
else
  if [[ $# != 0 ]]; then
    if [[ $# != 2 || "$1" != --demo ]]; then
      echo "Usage: $0 [--demo normal|capacity|recovery|expiry|all | --agent-demo | --agent-browser]" >&2
      exit 2
    fi
    case "$2" in
      normal|capacity|recovery|expiry|all) suite="$2" ;;
      *) echo "Unknown Worker demo: $2" >&2; exit 2 ;;
    esac
  fi
  test_selector="$(worker_demo_selector "$suite")"
  required_inventory="$(worker_demo_required_tests "$suite")"
  mapfile -t required_tests <<< "$required_inventory"
fi
[[ -n "${AGENT_TEST_DATABASE_URL:-}" ]] || {
  echo 'AGENT_TEST_DATABASE_URL must point to a dedicated test PostgreSQL instance' >&2
  exit 1
}
if [[ -n "${WORKER_ACCEPTANCE_LOG_DIR:-}" ]]; then
  mkdir -p -- "$WORKER_ACCEPTANCE_LOG_DIR"
  log_dir="$(cd -- "$WORKER_ACCEPTANCE_LOG_DIR" && pwd)"
  for previous_log in build.log environment.log execution.log result.log; do
    [[ ! -e "$log_dir/$previous_log" ]] || {
      echo 'WORKER_ACCEPTANCE_LOG_DIR already contains acceptance logs; choose a fresh directory' >&2
      exit 1
    }
  done
else
  mkdir -p -- "$repository_root/.cache/worker-acceptance"
  log_dir="$(mktemp -d "$repository_root/.cache/worker-acceptance/run-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"
fi
printf 'Worker acceptance logs: %s\n' "$log_dir"

if [[ -z "${SANDBOX_TEST_BIN_DIR:-}" ]]; then
  sandbox_bin_dir="$log_dir/bin"
  source_cache="${PROFILE_BUNDLE_SOURCE_CACHE:-$repository_root/.cache/profile-sources}"
  mkdir -p -- "$sandbox_bin_dir"
  (
    cd -- "$repository_root"
    export CGO_ENABLED=0
    go build -o "$sandbox_bin_dir/sandboxd" ./cmd/sandboxd
    go build -trimpath -buildvcs=false -ldflags=-buildid= -o "$sandbox_bin_dir/sandbox-init" ./cmd/sandbox-init
    go build -o "$sandbox_bin_dir/sandbox-waiting-init" ./tests/testdata/sandbox-waiting-init
    go build -o "$sandbox_bin_dir/worker" ./cmd/worker
    go build -o "$sandbox_bin_dir/control-plane" ./cmd/control-plane
    go build -o "$sandbox_bin_dir/profile-bundle" ./cmd/profile-bundle
    go test -c -tags='sandbox_root,profilebundle_root' -o "$sandbox_bin_dir/t05-tests" ./tests
    "$sandbox_bin_dir/profile-bundle" build \
      --lock profiles/python-data-v1/profile.lock.json --source-cache "$source_cache" \
      --system-call-policy profiles/python-data-v1/system-call-policy.json \
      --sandbox-init "$sandbox_bin_dir/sandbox-init" --output "$sandbox_bin_dir/python.bundle"
  ) 2>&1 | tee "$log_dir/build.log"
else
  sandbox_bin_dir="$(cd -- "$SANDBOX_TEST_BIN_DIR" && pwd)"
fi
for binary in sandboxd sandbox-init sandbox-waiting-init worker control-plane profile-bundle t05-tests; do
  [[ -x "$sandbox_bin_dir/$binary" ]] || { echo "Missing executable: $sandbox_bin_dir/$binary" >&2; exit 1; }
done
[[ -f "$sandbox_bin_dir/python.bundle" ]] || { echo 'Missing python.bundle' >&2; exit 1; }
{
  uname -sr
  date -u +%Y-%m-%dT%H:%M:%SZ
  printf 'Worker suite: %s\nTest selector: %s\n' "$suite" "$test_selector"
  sha256sum "$sandbox_bin_dir/sandboxd" "$sandbox_bin_dir/worker" "$sandbox_bin_dir/control-plane" "$sandbox_bin_dir/t05-tests" "$sandbox_bin_dir/python.bundle"
} > "$log_dir/environment.log"

privilege=()
if [[ "$EUID" != 0 ]]; then privilege=(sudo -n); fi
driver_port=
timeout=300s
if [[ "$suite" == agent-demo ]]; then timeout=31m; fi
if [[ "$suite" == agent-browser ]]; then
  [[ "$EUID" != 0 ]] || { echo 'Launch browser acceptance as an unprivileged operator with sudo access.' >&2; exit 1; }
  command -v chromedriver >/dev/null || { echo 'ChromeDriver is required' >&2; exit 1; }
  driver_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
  env -u AGENT_TEST_DATABASE_URL -u AGENT_MODEL_CREDENTIAL chromedriver --port="$driver_port" > "$log_dir/chromedriver.log" 2>&1 &
  driver_pid=$!
  trap 'status=$?; if ((status)); then cat "$log_dir/chromedriver.log"; fi; kill "$driver_pid" 2>/dev/null || true; wait "$driver_pid" || true' EXIT
  curl --noproxy '*' --retry 8 --retry-connrefused --retry-delay 1 --max-time 3 -fsS "http://127.0.0.1:$driver_port/status" >/dev/null
  kill -0 "$driver_pid"
fi
{
  cat -- "$repository_root/tests/sandbox-cgroup-fixture.sh"
  printf '\nexport AGENT_TEST_DATABASE_URL=%q\n' "$AGENT_TEST_DATABASE_URL"
} | "${privilege[@]}" unshare --mount --pid --fork --mount-proc --propagation private \
  bash -c '
    set -euo pipefail
    # Stdin carries the helper and test-only connection string across sudo,
    # without exposing the connection string in process arguments or logs.
    source /proc/self/fd/0
    exec </dev/null
    cd -- "$1"
    mount -t tmpfs -o size=1g,mode=1777,nosuid,nodev tmpfs /tmp
    mkdir /tmp/worker-bin
    cp -- ./sandboxd ./sandbox-init ./sandbox-waiting-init ./worker ./control-plane ./profile-bundle ./t05-tests ./python.bundle /tmp/worker-bin/
    cd /
    prepare_sandbox_test_cgroup sandbox-worker "${2:-}"
    export SANDBOXD_CLI=/tmp/worker-bin/sandboxd SANDBOX_INIT_CLI=/tmp/worker-bin/sandbox-init
    export SANDBOX_WAITING_INIT_CLI=/tmp/worker-bin/sandbox-waiting-init
    export WORKER_CLI=/tmp/worker-bin/worker CONTROL_PLANE_CLI=/tmp/worker-bin/control-plane
    export PROFILE_BUNDLE_CLI=/tmp/worker-bin/profile-bundle SANDBOX_EXECUTION_BUNDLE=/tmp/worker-bin/python.bundle
    uname -sr
    export AGENT_TEST_DRIVER_PORT="$4"
    /tmp/worker-bin/t05-tests -test.v -test.run="$3" -test.timeout="$5"
  ' worker-execution "$sandbox_bin_dir" "${SANDBOX_TEST_CGROUP_PARENT:-}" "$test_selector" "$driver_port" "$timeout" \
  2>&1 | tee "$log_dir/execution.log"

worker_require_passing_tests "$log_dir/execution.log" "${required_tests[@]}"
if [[ "$suite" == acceptance ]]; then
  printf '%s\n' 'T24_WORKER_EXECUTION_PASS' | tee "$log_dir/result.log"
elif [[ "$suite" == agent-browser ]]; then
  grep -Eq 'Chrome reconnected at Last-Event-ID [1-9][0-9]*$' "$log_dir/execution.log"
  grep -Fq 'Chrome: restored the active Run submitted between the two history reads' "$log_dir/execution.log"
  grep -Fq 'Chrome: restored a pre-Run Message without inventing a Run' "$log_dir/execution.log"
  grep -q '^AGENT_BROWSER_PASS$' "$log_dir/execution.log"
  printf '%s\n' 'AGENT_CONSOLE_BROWSER_VERIFIED' | tee "$log_dir/result.log"
else
  printf 'WORKER_DEMO_%s_PASS (%d required tests, no skips)\n' "${suite^^}" "${#required_tests[@]}" | tee "$log_dir/result.log"
fi
