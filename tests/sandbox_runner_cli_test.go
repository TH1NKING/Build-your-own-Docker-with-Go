//go:build linux

package workspace_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxRunnerRequiresCompletePassingContracts(t *testing.T) {
	for _, test := range []struct {
		name string
		log  string
		pass bool
	}{
		{"complete", "--- PASS: TestContract (0.01s)\nPASS\n", true},
		{"zero-tests", "testing: warning: no tests to run\nPASS\n", false},
		{"empty-child", "--- PASS: TestContract (0.01s)\ntesting: warning: no tests to run\nPASS\n", false},
		{"missing-final-pass", "--- PASS: TestContract (0.01s)\n", false},
		{"stale-contract", "--- PASS: TestOldContract (0.01s)\nPASS\n", false},
		{"same-prefix", "--- PASS: TestContractOther (0.01s)\nPASS\n", false},
		{"skip", "--- SKIP: TestContract (0.01s)\nPASS\n", false},
		{"skipped-child", "    --- SKIP: TestContract/probe (0.01s)\n--- PASS: TestContract (0.01s)\nPASS\n", false},
		{"failed-child", "    --- FAIL: TestContract/probe (0.01s)\n--- PASS: TestContract (0.01s)\nPASS\n", false},
		{"child-only", "    --- PASS: TestContract/probe (0.01s)\nPASS\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			logFile := filepath.Join(t.TempDir(), "execution.log")
			if err := os.WriteFile(logFile, []byte(test.log), 0o600); err != nil {
				t.Fatal(err)
			}
			command := exec.Command("bash", "-c", `set -euo pipefail; source "$1"; sandbox_require_passed_tests "$2" TestContract`, "test", filepath.Join(repositoryRoot(t), "tests", "sandbox-test-result.sh"), logFile)
			command.Env = append(os.Environ(), "SANDBOX_TEST_RUN=^TestContract$")
			output, err := command.CombinedOutput()
			if (err == nil) != test.pass {
				t.Fatalf("pass=%t, want %t: %v\n%s", err == nil, test.pass, err, output)
			}
		})
	}
}

func TestSandboxRunnerRequiresMatchingSubtest(t *testing.T) {
	const parent = "TestSandboxRunnerRequiresCompletePassingContracts"
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Exercise Go's real parent-only PASS output as well as a successful child.
	for _, test := range []struct {
		selectChild string
		checkChild  string
		pass        bool
	}{
		{"^complete$", "^complete$", true},
		{"^missing$", "^missing$", false},
		{"^complete$", "^other$", false},
		{"^complete$", "^complete$/^missing$", false},
	} {
		selector := "^" + parent + "$/"
		log, err := exec.Command(binary, "-test.v", "-test.run="+selector+test.selectChild).CombinedOutput()
		if err != nil || !strings.Contains(string(log), "--- PASS: "+parent+" (") {
			t.Fatalf("expected a passing parent for %q: %v\n%s", test.selectChild, err, log)
		}
		logFile := filepath.Join(t.TempDir(), "execution.log")
		if err := os.WriteFile(logFile, log, 0o600); err != nil {
			t.Fatal(err)
		}
		check := exec.Command("bash", "-c", `set -euo pipefail; source "$1"; sandbox_require_passed_tests "$2" "$3"`, "test", filepath.Join(repositoryRoot(t), "tests", "sandbox-test-result.sh"), logFile, parent)
		check.Env = append(os.Environ(), "SANDBOX_TEST_RUN="+selector+test.checkChild)
		if output, err := check.CombinedOutput(); (err == nil) != test.pass {
			t.Fatalf("ran %q, checked %q, want pass=%t: %v\n%s\n%s", test.selectChild, test.checkChild, test.pass, err, output, log)
		}
	}
}

func TestSandboxRunnerPreservesRunnerAndLogFailures(t *testing.T) {
	for _, test := range []struct {
		name    string
		logFile string
		command string
		code    int
	}{
		{"runner-fails-after-pass", filepath.Join(t.TempDir(), "execution.log"), "printf 'PASS\\n'; exit 23", 23},
		{"log-write-fails", "/dev/full", "printf 'PASS\\n'", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.Command("bash", "-c", `set -euo pipefail; source "$1"; sandbox_run_logged "$2" bash -c "$3"`, "test", filepath.Join(repositoryRoot(t), "tests", "sandbox-test-result.sh"), test.logFile, test.command)
			output, err := command.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != test.code {
				t.Fatalf("exit=%v, want %d\n%s", err, test.code, output)
			}
		})
	}
}

func TestSandboxDemoRejectsMissingContractsBeforePrivilege(t *testing.T) {
	for _, test := range []struct {
		name      string
		inventory string
		message   string
	}{
		{"empty-binary", "", "No Sandbox tests match"},
		{"stale-binary", "TestSandboxExecutionAttachmentsProcessReadOnlyInputAndExtractOutput\n", "Missing required contract in test binary"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bin := t.TempDir()
			for _, name := range []string{"sandboxd", "sandbox-init", "sandbox-waiting-init", "profile-bundle"} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// A harmless binary double: no namespace, mount or cgroup operation
			// should be reached when a prepared binary lacks the demo inventory.
			stub := "#!/bin/sh\ncat <<'INVENTORY'\n" + test.inventory + "INVENTORY\n"
			if err := os.WriteFile(filepath.Join(bin, "t05-tests"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "python.bundle"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			command := exec.Command("bash", filepath.Join(repositoryRoot(t), "tests", "run-sandbox-file-demo-linux.sh"), "all")
			command.Env = append(os.Environ(), "SANDBOX_TEST_BIN_DIR="+bin, "SANDBOX_TEST_RUN=ambient-selector-must-be-overridden")
			output, err := command.CombinedOutput()
			if err == nil || !strings.Contains(string(output), test.message) {
				t.Fatalf("expected early inventory failure %q: %v\n%s", test.message, err, output)
			}
		})
	}
}
