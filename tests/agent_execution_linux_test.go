//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workerapi"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

func unprivilegedWorkerFixture(t *testing.T, args ...string) (sandboxSupervisorFixture, string) {
	t.Helper()
	setpriv, err := exec.LookPath("setpriv")
	if err != nil {
		t.Fatal(err)
	}
	fixture, identity := installedSandboxExecutionFixture(t)
	// Only the socket becomes accessible to the Worker. Runtime roots remain private.
	if err := os.Chmod(filepath.Dir(filepath.Dir(fixture.socketPath)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Dir(fixture.socketPath), 0, 65534); err != nil {
		t.Fatal(err)
	}
	fixture.launchPrefix = []string{setpriv, "--regid=65534", "--clear-groups"}
	options := []string{"--subuid-start", "200000", "--subgid-start", "400000", "--subid-count", "131072"}
	t.Cleanup(startSandboxSupervisor(t, fixture, append(options, args...)...))
	return fixture, identity
}

type agentLab struct {
	db           string
	socket       string
	workerArgs   []string
	identity     string
	process      *os.Process
	local        *sandboxsupervisor.Client
	api          string
	worker       *workerapi.Client
	startWorker  func()
	stopPlane    func()
	restartPlane func()
}

// Every process runs the shipped binary. Only the external model is simulated.
func newAgentLab(t *testing.T, choose func(modelsim.Request) modelsim.Reply, options ...string) *agentLab {
	return agentWithSupervisor(t, choose, nil, options...)
}

func agentWithSupervisor(t *testing.T, choose func(modelsim.Request) modelsim.Reply, supervisor []string, options ...string) *agentLab {
	t.Helper()
	fixture, identity := unprivilegedWorkerFixture(t, supervisor...)
	credentials, db := workerCredentialStore(t)
	provider := httptest.NewServer(modelsim.Handler(choose))
	t.Cleanup(provider.Close)
	cert, key, roots := controlPlaneCertificate(t)
	start := func(public, private string) (string, string, func()) {
		return launchPlane(t, os.Getenv("CONTROL_PLANE_CLI"), db, provider.URL, cert, key, private, public, options...)
	}
	api, origin, stop := start("127.0.0.1:0", "127.0.0.1:0")
	issued, err := credentials.Provision(t.Context(), "agent-worker", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)
	client, err := workerapi.NewClient(origin, issued.Token, &http.Client{Transport: transport, Timeout: 4 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	directory := shortSandboxSupervisorTemporaryDirectory(t)
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(directory, "credential")
	if err := os.WriteFile(file, []byte(issued.Token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(file, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	pem, err := os.ReadFile(cert)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(directory, "ca.crt")
	if err := os.WriteFile(ca, pem, 0644); err != nil {
		t.Fatal(err)
	}
	lab := &agentLab{db: db, api: api, worker: client, stopPlane: stop, identity: identity, socket: fixture.socketPath}
	lab.local = sandboxsupervisor.NewClient(fixture.socketPath)
	lab.restartPlane = func() {
		_, _, lab.stopPlane = start(strings.TrimPrefix(origin, "https://"), strings.TrimSuffix(strings.TrimPrefix(api, "http://"), "/operator/v1"))
	}
	lab.startWorker = func() {
		cmd := exec.Command(os.Getenv("WORKER_CLI"), "--control-plane", origin, "--credential-file", file,
			"--ca-file", ca, "--supervisor-socket", lab.socket, "--profile-identity", identity, "--poll-wait=1s", "--retry-interval=50ms")
		cmd.Args = append(cmd.Args, lab.workerArgs...)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lab.process = cmd.Process
		t.Cleanup(func() {
			_ = cmd.Process.Signal(syscall.SIGCONT)
			_ = cmd.Process.Signal(os.Interrupt)
			timer := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
			defer timer.Stop()
			if err := cmd.Wait(); err != nil {
				t.Errorf("agent Worker exited: %v", err)
			}
		})
	}
	return lab
}

func (lab *agentLab) cleaned(t *testing.T) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	for {
		capacity, err := lab.worker.Capacity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if capacity.Occupied == 0 {
			assertNoResourceCgroups(t)
			t.Logf("Worker released all %d slots. No remaining Sandbox cgroups.", capacity.Available)
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func pythonReply(id, source, stdin string) modelsim.Reply {
	arguments, _ := json.Marshal(map[string]string{"source": source, "stdin": stdin})
	return modelsim.Reply{Call: &model.ToolCall{Type: "function", ID: id, Function: model.Function{Name: "execute_python", Arguments: string(arguments)}}}
}

func resultFromRequest(r modelsim.Request) (sandboxsupervisor.ExecutePythonResult, bool) {
	var result sandboxsupervisor.ExecutePythonResult
	n := len(r.Messages)
	if n < 2 || r.Messages[n-1].Role != "tool" || len(r.Messages[n-2].ToolCalls) != 1 || r.Messages[n-2].ToolCalls[0].ID != r.Messages[n-1].ToolCallID {
		return result, false
	}
	err := json.Unmarshal([]byte(r.Messages[n-1].Content), &result)
	return result, err == nil
}

func answer(t *testing.T, c string) string {
	t.Helper()
	var messages []struct{ Role, Content string }
	operatorRequest(t, "GET", c+"/messages", "", 200, &messages)
	if len(messages) < 2 || messages[len(messages)-1].Role != "assistant" {
		t.Fatalf("missing final answer: %+v", messages)
	}
	return messages[len(messages)-1].Content
}

func TestWorkerExecutionAgentRun(t *testing.T) {
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		last := r.Messages[len(r.Messages)-1]
		if last.Role == "user" {
			return pythonReply("square", "import os\nassert os.getuid() == 1000\nprint(int(input()) ** 2)", last.Content)
		}
		result, ok := resultFromRequest(r)
		if !ok || result.ExitCode != 0 || result.TerminalReason != "exited" {
			return modelsim.Reply{Status: 400}
		}
		return modelsim.Reply{Content: strings.TrimSpace(result.Stdout)}
	})
	lab.startWorker()
	c := createConversation(t, lab.api)
	value := 37
	r := submitMessage(t, c, strconv.Itoa(value))
	end := waitForState(t, lab.api, r.ID, "succeeded")
	if end.Attempts != 2 || end.ToolCalls != 1 || answer(t, c) != strconv.Itoa(value*value) {
		t.Fatalf("single tool outcome: %+v", end)
	}
	var chain []string
	var execution string
	for _, e := range readEvents(t, lab.api, r.ID, 0, "") {
		if e.Type != "delta" {
			chain = append(chain, e.Type)
		}
		if e.Type == "tool_call" {
			execution = e.ExecutionID
		}
		if e.Type == "result" && (execution == "" || e.ExecutionID != execution) {
			t.Fatal("unpaired Execution Result")
		}
	}
	if got := strings.Join(chain, ","); got != "submitted,model_started,tool_call,waiting,executing,result,model_started,finished" {
		t.Errorf("operator timeline: %s", got)
	}
	lab.cleaned(t)
	t.Logf("T26: %v", chain)
}
