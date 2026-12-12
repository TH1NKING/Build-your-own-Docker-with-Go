//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/executionqueue"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/worker"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workerapi"
)

func TestWorkerExecutionRecoversTheSameSandboxAfterHTTPSDisconnection(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		delay         time.Duration
		blackhole     bool
		pendingResult bool
	}{{"during_execution", 2 * time.Second, false, false}, {"pending_result", 100 * time.Millisecond, false, true}, {"pending_result_blackhole", 100 * time.Millisecond, true, true}} {
		t.Run(scenario.name, func(t *testing.T) {
			verifyWorkerHTTPSRecovery(t, scenario.delay, scenario.blackhole, scenario.pendingResult)
		})
	}
}

func TestWorkerExecutionHealthyHeartbeatsDoNotHideReportFailure(t *testing.T) {
	fixture, identity := installedSandboxExecutionFixture(t)
	t.Cleanup(startSandboxSupervisor(t, fixture, "--subuid-start", "200000", "--subgid-start", "300000", "--subid-count", "65536", "--cgroup-root", os.Getenv("SANDBOX_CGROUP_ROOT")))
	api, _ := workerExecutionControlPlane(t, "print('one result')", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/worker/v1/complete" {
				http.Error(w, "report unavailable", 503)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	node, err := worker.New(worker.Config{API: api, SupervisorSocket: fixture.socketPath, ProfileIdentity: identity, ReportTimeout: 500 * time.Millisecond, RetryInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	claimed, err := node.RunOnce(ctx)
	if !claimed || err == nil || ctx.Err() != nil || (!strings.Contains(err.Error(), "reporting budget exhausted") && !errors.Is(err, context.DeadlineExceeded)) {
		t.Fatalf("healthy authority must not suspend reporting forever: claimed=%v err=%v", claimed, err)
	}
	assertNoResourceCgroups(t)
	t.Log("DEMO recovery: healthy heartbeats did not hide repeated result-report failures; reporting budget expired and Sandbox resources were cleaned")
}

func TestWorkerExecutionCommittedResultAcknowledgementHasABoundedWait(t *testing.T) {
	fixture, identity := installedSandboxExecutionFixture(t)
	t.Cleanup(startSandboxSupervisor(t, fixture, "--subuid-start", "200000", "--subgid-start", "300000", "--subid-count", "65536", "--cgroup-root", os.Getenv("SANDBOX_CGROUP_ROOT")))
	var committed atomic.Bool
	api, readResult := workerExecutionControlPlane(t, "print('durable original result')", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/worker/v1/complete" {
				next.ServeHTTP(w, r)
				return
			}
			if committed.CompareAndSwap(false, true) {
				recorder := httptest.NewRecorder()
				next.ServeHTTP(recorder, r)
				if recorder.Code != http.StatusNoContent {
					t.Errorf("result was not committed before ACK loss: %d", recorder.Code)
				}
				connection, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = connection.Close()
				return
			}
			http.Error(w, "acknowledgement unavailable", 503)
		})
	})
	node, err := worker.New(worker.Config{API: api, SupervisorSocket: fixture.socketPath, ProfileIdentity: identity, ReportTimeout: 500 * time.Millisecond, RetryInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	claimed, err := node.RunOnce(ctx)
	if !claimed || err == nil || ctx.Err() != nil || (!strings.Contains(err.Error(), "reporting budget exhausted") && !errors.Is(err, context.DeadlineExceeded)) {
		t.Fatalf("committed result ACK wait was not bounded by its report budget: claimed=%v err=%v", claimed, err)
	}
	result := readResult()
	if result.ExitCode != 0 || result.Stdout != "durable original result\n" {
		t.Fatalf("ACK failure changed durable result: %+v", result)
	}
	capacity, err := api.Capacity(context.Background())
	if err != nil || capacity.Occupied != 0 {
		t.Fatalf("committed result kept cleaned capacity: %+v %v", capacity, err)
	}
	assertNoResourceCgroups(t)
	t.Log("DEMO recovery: permanently lost result acknowledgement exhausted its bounded wait; original committed result survived and cleaned capacity was released")
}

func verifyWorkerHTTPSRecovery(t *testing.T, workloadDelay time.Duration, blackhole, pendingResult bool) {
	t.Helper()
	fixture, identity := installedSandboxExecutionFixture(t)
	t.Cleanup(startSandboxSupervisor(t, fixture,
		"--subuid-start", "200000", "--subgid-start", "300000", "--subid-count", "65536",
		"--cgroup-root", os.Getenv("SANDBOX_CGROUP_ROOT")))
	queue, credentials := workerQueueFixture(t, time.Second, 3*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	issued, err := credentials.Provision(ctx, "recover-worker", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Enqueue(ctx, executionqueue.Execution{ExecutionID: "recover-execution", AgentRunID: "recover-run", Source: fmt.Sprintf("import time\nopen('once', 'x').write('original sandbox')\ntime.sleep(%f)\nprint(open('once').read())", workloadDelay.Seconds())}); err != nil {
		t.Fatal(err)
	}
	var disconnected atomic.Bool
	var disconnectReport sync.Once
	restored := make(chan struct{})
	var restoreOnce sync.Once
	restore := func() { disconnected.Store(false); restoreOnce.Do(func() { close(restored) }) }
	handler := workerapi.NewHandler(queue)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Inject a result-pending outage at the real reporting boundary. A
		// 100 ms polling race against Python completion is unreliable on VMs.
		if pendingResult && r.URL.Path == "/worker/v1/complete" {
			disconnectReport.Do(func() { disconnected.Store(true) })
		}
		if disconnected.Load() {
			if !blackhole {
				http.Error(w, "connection unavailable", http.StatusServiceUnavailable)
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-restored:
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	defer restore()
	api, err := workerapi.NewClient(server.URL, issued.Token, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	node, err := worker.New(worker.Config{API: api, SupervisorSocket: fixture.socketPath, ProfileIdentity: identity, RetryInterval: 20 * time.Millisecond, ReportTimeout: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	sweepCtx, stopSweep := context.WithCancel(ctx)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-ticker.C:
				if err := queue.SweepRecovery(sweepCtx); err != nil && sweepCtx.Err() == nil {
					t.Errorf("recovery sweep: %v", err)
					return
				}
			}
		}
	}()
	defer func() { stopSweep(); <-swept }()
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := node.RunOnce(runCtx); done <- err }()
	defer stop()
	local := sandboxsupervisor.NewClient(fixture.socketPath)
	var original string
	for {
		record, err := queue.Get(ctx, "recover-execution")
		if err != nil {
			t.Fatal(err)
		}
		if record.SandboxID != "" {
			response, err := local.GetExecutionResult(ctx, sandboxsupervisor.GetExecutionResultRequest{RequestID: "observe-running", SandboxID: record.SandboxID, ExecutionID: "recover-execution"})
			running := err == nil && response.Error != nil && response.Error.Code == sandboxsupervisor.ErrorCodeResultNotReady
			retained := err == nil && response.Error == nil && response.Result != nil && disconnected.Load()
			if (!pendingResult && running) || (pendingResult && retained) {
				original = record.SandboxID
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("Execution never became observable in its original Sandbox")
		case err := <-done:
			t.Fatalf("Worker stopped before disconnect: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	disconnected.Store(true)
	t.Logf("DEMO recovery: injected HTTPS outage; original Sandbox=%s, result_pending=%v, unresponsive_requests=%v", original, pendingResult, blackhole)
	for {
		record, err := queue.Get(ctx, "recover-execution")
		if err != nil {
			t.Fatal(err)
		}
		if record.State == "recovering" {
			t.Logf("DEMO recovery: missed heartbeat moved Execution to %s while the original Sandbox remained assigned", record.State)
			break
		}
		if record.State == "worker_lost" {
			t.Fatal("temporary HTTPS disconnect destroyed recoverable work")
		}
		select {
		case <-ctx.Done():
			t.Fatal("missing heartbeat never entered durable recovery")
		case <-time.After(10 * time.Millisecond):
		}
	}
	inspection, err := local.InspectSandbox(ctx, sandboxsupervisor.InspectSandboxRequest{RequestID: "verify-original", SandboxID: original})
	if err != nil || inspection.Error != nil || inspection.Result == nil || inspection.Result.SandboxID != original {
		t.Fatalf("HTTPS outage lost the original Sandbox: %+v %v", inspection, err)
	}
	restore()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("same Worker failed to recover: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Worker did not finish recovered Execution")
	}
	record, err := queue.Get(ctx, "recover-execution")
	if err != nil || record.State != "completed" || record.SandboxID != original || record.Result == nil || record.Result.ExitCode != 0 || record.Result.Stdout != "original sandbox\n" {
		t.Fatalf("recovery changed the Execution or Sandbox: %+v %v", record, err)
	}
	capacity, err := api.Capacity(ctx)
	if err != nil || capacity.Occupied != 0 {
		t.Fatalf("recovered Sandbox did not release capacity after cleanup: %+v %v", capacity, err)
	}
	assertNoResourceCgroups(t)
	t.Logf("DEMO recovery: HTTPS restored; same Worker completed in original Sandbox=%s, state=%s, occupied=%d after cleanup", record.SandboxID, record.State, capacity.Occupied)
}

func TestWorkerExecutionRecoveryExpiryCleansUpWithoutReplayingWork(t *testing.T) {
	fixture, identity := installedSandboxExecutionFixture(t)
	t.Cleanup(startSandboxSupervisor(t, fixture, "--subuid-start", "200000", "--subgid-start", "300000", "--subid-count", "65536", "--cgroup-root", os.Getenv("SANDBOX_CGROUP_ROOT")))
	const lease = 500 * time.Millisecond
	const window = 1500 * time.Millisecond
	queue, credentials := workerQueueFixture(t, lease, window)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	issued, err := credentials.Provision(ctx, "expiry-worker", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Enqueue(ctx, executionqueue.Execution{ExecutionID: "expiry-execution", AgentRunID: "expiry-run", Source: "import time\nopen('once','x').write('never replay')\ntime.sleep(5)\nprint('must not finish')"}); err != nil {
		t.Fatal(err)
	}
	var beats atomic.Int32
	var restored atomic.Bool
	firstMiss := make(chan struct{})
	handler := workerapi.NewHandler(queue)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !restored.Load() && r.URL.Path == "/worker/v1/heartbeat" {
			if n := beats.Add(1); n > 1 {
				if n == 2 {
					close(firstMiss)
				}
				http.Error(w, "heartbeat unavailable", 503)
				return
			}
		}
		if !restored.Load() && r.URL.Path == "/worker/v1/recover" {
			http.Error(w, "heartbeat unavailable", 503)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	api, err := workerapi.NewClient(server.URL, issued.Token, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	config := worker.Config{API: api, SupervisorSocket: fixture.socketPath, ProfileIdentity: identity, RetryInterval: 20 * time.Millisecond, PollWait: 20 * time.Millisecond}
	node, err := worker.New(config)
	if err != nil {
		t.Fatal(err)
	}
	// Release itself can mark an Execution worker_lost. Observe the original
	// Sandbox while its lease has lapsed and before cleanup can mask early loss.
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	var claimed bool
	var runErr error
	var elapsed time.Duration
	started := time.Now()
	go func() {
		defer close(done)
		claimed, runErr = node.RunOnce(runCtx)
		elapsed = time.Since(started)
	}()
	defer func() { stop(); <-done }()
	select {
	case <-firstMiss:
	case <-done:
		t.Fatalf("Worker stopped before the first missed heartbeat: %v", runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	original, err := queue.Get(ctx, "expiry-execution")
	if err != nil || original.SandboxID == "" || original.RecoveryUntil == nil {
		t.Fatalf("missing original Sandbox or recovery deadline: %+v %v", original, err)
	}
	select {
	case <-done:
		t.Fatalf("Worker stopped during the recovery window after %s: %v", elapsed, runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(lease + window/3):
	}
	during, err := queue.Get(ctx, "expiry-execution")
	if err != nil || during.State != "recovering" || during.SandboxID != original.SandboxID || during.RecoveryUntil == nil || !during.RecoveryUntil.Equal(*original.RecoveryUntil) {
		t.Fatalf("original recovery reservation changed: %+v %v", during, err)
	}
	local := sandboxsupervisor.NewClient(fixture.socketPath)
	inspection, err := local.InspectSandbox(ctx, sandboxsupervisor.InspectSandboxRequest{RequestID: "inspect-before-expiry", SandboxID: original.SandboxID})
	if err != nil || inspection.Error != nil || inspection.Result == nil || inspection.Result.SandboxID != original.SandboxID {
		t.Fatalf("original Sandbox lost before recovery expiry: %+v %v", inspection, err)
	}
	if capacity, err := api.Capacity(ctx); err != nil || capacity.Occupied != 1 {
		t.Fatalf("recovery released capacity early: %+v %v", capacity, err)
	}
	t.Logf("DEMO expiry: state=recovering, original Sandbox=%s live and capacity retained", original.SandboxID)
	<-done
	// RunOnce starts before the first successful heartbeat. Use this conservative
	// monotonic lower bound instead of comparing database and host clocks.
	if !claimed || !errors.Is(runErr, worker.ErrWorkerLost) || elapsed < lease+window {
		t.Fatalf("expected loss only after %s: claimed=%v elapsed=%s err=%v", lease+window, claimed, elapsed, runErr)
	}
	record, err := queue.Get(ctx, "expiry-execution")
	if err != nil || record.State != "worker_lost" || record.Result != nil || record.SandboxID != original.SandboxID {
		t.Fatalf("expired recovery accepted a result: %+v %v", record, err)
	}
	if capacity, err := api.Capacity(ctx); err != nil || capacity.Occupied != 0 {
		t.Fatalf("expiry cleanup retained capacity: %+v %v", capacity, err)
	}
	assertNoResourceCgroups(t)
	t.Logf("DEMO expiry: bounded recovery expired; state=%s, elapsed=%s, result absent, original Sandbox cgroups cleaned, occupied=0", record.State, elapsed.Round(time.Millisecond))
	restored.Store(true)
	if next, err := api.Claim(ctx, 0); err != nil || next != nil {
		t.Fatalf("lost Execution was automatically replayed: %+v %v", next, err)
	}
	t.Log("DEMO expiry: HTTPS restored; claiming again returned no work, so the uncertain Execution was not replayed")
	if err := queue.Enqueue(ctx, executionqueue.Execution{ExecutionID: "explicit-retry", AgentRunID: "explicit-new-run", Source: "print('explicit new run')"}); err != nil {
		t.Fatal(err)
	}
	replacement, err := worker.New(config)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := replacement.RunOnce(ctx); !claimed || err != nil {
		t.Fatalf("explicit replacement Agent Run failed: %v %v", claimed, err)
	}
	result, err := queue.Get(ctx, "explicit-retry")
	if err != nil || result.Result == nil || result.Result.Stdout != "explicit new run\n" {
		t.Fatalf("replacement run did not complete: %+v %v", result, err)
	}
	assertNoResourceCgroups(t)
	t.Log("DEMO expiry: an explicit new Agent Run completed successfully after the lost Execution; no automatic retry was created")
}
