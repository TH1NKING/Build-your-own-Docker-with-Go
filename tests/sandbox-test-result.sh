#!/usr/bin/env bash
# Shared by the real-kernel runners. An exit status of zero alone is not proof
# that Go ran a test: an empty selector and skipped tests both exit successfully.

sandbox_run_logged() {
  local log_file="$1"
  shift
  local statuses
  if "$@" 2>&1 | tee "$log_file"; then
    return 0
  else
    statuses=("${PIPESTATUS[@]}")
    if (( statuses[0] != 0 )); then
      printf 'Sandbox runner failed (exit %s); log: %s\n' "${statuses[0]}" "$log_file" >&2
      return "${statuses[0]}"
    fi
    printf 'Sandbox runner could not retain log: %s\n' "$log_file" >&2
    return "${statuses[1]}"
  fi
}

# -test.list can only enumerate parents. For a slash selector, require a
# passing path through every requested level, even if the parent passed.
sandbox_has_passing_subtest() {
  local log_file="$1" parent="$2" selector="$3" prefix result name rest level
  local -a filters parts
  IFS=/ read -r -a filters <<< "$selector"
  while read -r prefix result name rest; do
    [[ "$prefix" == --- && "$result" == PASS: && "$name" == "$parent/"* ]] || continue
    IFS=/ read -r -a parts <<< "$name"
    (( ${#parts[@]} >= ${#filters[@]} )) || continue
    for ((level=1; level<${#filters[@]}; level++)); do
      [[ "${parts[level]}" =~ ${filters[level]} ]] || break
    done
    if (( level == ${#filters[@]} )); then return 0; fi
  done < "$log_file"
  return 1
}

sandbox_require_passed_tests() {
  local log_file="$1" required_test missing=0
  shift
  if grep -Eq '^[[:space:]]*--- (SKIP|FAIL):|^FAIL$|^testing: warning: no tests to run$' "$log_file"; then
    printf 'Sandbox validation rejects empty, skipped or failed tests; log: %s\n' "$log_file" >&2
    return 1
  fi
  if ! grep -Eq '^--- PASS: Test[^[:space:]]+ \(' "$log_file" ||
     ! grep -qx 'PASS' "$log_file"; then
    printf 'Sandbox validation has no complete passing test suite; log: %s\n' "$log_file" >&2
    return 1
  fi
  for required_test in "$@"; do
    # Use a fixed string so test names cannot accidentally become regexes.
    if ! grep -F -- "--- PASS: $required_test (" "$log_file" | grep -q '^--- PASS:'; then
      printf 'Missing required passing contract: %s\n' "$required_test" >&2
      missing=1
    elif [[ "${SANDBOX_TEST_RUN:-}" == */* ]] &&
         ! sandbox_has_passing_subtest "$log_file" "$required_test" "$SANDBOX_TEST_RUN"; then
      printf 'Missing passing subtest for %s matching %s\n' "$required_test" "$SANDBOX_TEST_RUN" >&2
      missing=1
    fi
  done
  (( missing == 0 ))
}

sandbox_select_contracts() {
  # Each argument is an exact top-level Go test name from this checkout.
  export SANDBOX_TEST_REQUIRED_TESTS
  export SANDBOX_TEST_RUN
  SANDBOX_TEST_REQUIRED_TESTS="$(printf '%s\n' "$@")"
  local joined
  joined="$(IFS='|'; printf '%s' "$*")"
  SANDBOX_TEST_RUN="^($joined)\$"
}
