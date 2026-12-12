//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/worker"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workerapi"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

// Only interrupt the response after the real Supervisor has acknowledged
// the result. Count launches separately from ACKs, including retries.
func TestWorkerExecutionLocalAcknowledgement(t *testing.T) {
	for _, mode := range []string{"lost", "delayed", "silent", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			lab := newAgentLab(t, sumScenario)
			var calls, acks atomic.Int32
			lab.socket = interceptSupervisor(t, lab.socket, func(c net.Conn, operation string, frame []byte) bool {
				switch operation {
				case sandboxsupervisor.OperationExecutePython:
					calls.Add(1)
				case sandboxsupervisor.OperationAcknowledgeResult:
					if !bytes.Contains(frame, []byte(`"result":{`)) {
						t.Errorf("Supervisor rejected ACK: %s", frame[4:])
						return false
					}
					n := acks.Add(1)
					switch {
					case mode == "lost" && n == 1:
						return false
					case mode == "silent" || mode == "delayed" && n == 1:
						// Wait for the client to abandon this attempt, with an independent
						// test deadline to catch an unbounded wait.
						_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
						if _, err := c.Read(make([]byte, 1)); err != io.EOF {
							t.Errorf("ACK connection remained open: %v", err)
						}
						return false
					case mode == "invalid":
						// A mismatched response identity is a protocol error, not a timeout.
						i := bytes.Index(frame, []byte(`"request_id":"`))
						if i < 0 {
							t.Errorf("missing request ID")
							return false
						}
						frame[i+len(`"request_id":"`)] = 'z'
					}
				}
				return true
			})
			lab.workerArgs = []string{"--report-timeout=1500ms"}
			lab.startWorker()
			c := createConversation(t, lab.api)
			r := submitMessage(t, c, "[17,-5,4]")
			events := readEvents(t, lab.api, r.ID, 0, "")
			end := events[len(events)-1]
			var results int
			for _, e := range events {
				if e.Type == "result" {
					results++
				}
			}
			t.Logf("%s: Python=%d local ACK=%d results=%d terminal=%s/%s", mode, calls.Load(), acks.Load(), results, end.State, end.Reason)
			if mode == "lost" || mode == "delayed" {
				if end.State != "succeeded" || calls.Load() != 2 || acks.Load() != 3 || results != 2 || answer(t, c) != "总和为 16" {
					t.Fatal("lost progress or replayed Python after one missed ACK")
				}
			} else {
				if end.State != "failed" || end.Reason != "worker_lost" || calls.Load() != 1 || results != 1 {
					t.Fatal("uncertain ACK must end only its Run")
				}
				if mode == "invalid" && acks.Load() != 1 || mode == "silent" && acks.Load() < 2 {
					t.Fatal("wrong ACK retry classification")
				}
			}
			lab.cleaned(t)
		})
	}
}

func interceptSupervisor(t *testing.T, upstream string, send func(net.Conn, string, []byte) bool) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(upstream), "ack.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 0, 65534); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	read := func(c net.Conn) []byte {
		var size uint32
		if err := binary.Read(c, binary.BigEndian, &size); err != nil || size > 64<<10 {
			return nil
		}
		frame := make([]byte, 4+size)
		binary.BigEndian.PutUint32(frame, size)
		if _, err := io.ReadFull(c, frame[4:]); err != nil {
			return nil
		}
		return frame
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close()
				req := read(client)
				var msg struct{ Operation string }
				if req == nil || json.Unmarshal(req[4:], &msg) != nil {
					return
				}
				server, err := net.Dial("unix", upstream)
				if err != nil {
					return
				}
				defer server.Close()
				if _, err = server.Write(req); err != nil {
					return
				}
				if reply := read(server); reply != nil && send(client, msg.Operation, reply) {
					_, _ = client.Write(reply)
				}
			}()
		}
	}()
	return path
}

// A healthy empty response resets the failure interval. A lost handoff
// response must resolve to the same child or release that child's slot.
func TestWorkerExecutionContinuationOutage(t *testing.T) {
	for _, mode := range []string{"outage", "stall", "incomplete", "long-backoff", "wait-and-retry", "separate-outages", "reconnect", "lost-transfer", "cancel-after-transfer", "unreachable-after-transfer"} {
		t.Run(mode, func(t *testing.T) {
			fixture, identity := installedSandboxExecutionFixture(t)
			t.Cleanup(startSandboxSupervisor(t, fixture, "--subuid-start", "200000", "--subgid-start", "300000", "--subid-count", "65536", "--cgroup-root", os.Getenv("SANDBOX_CGROUP_ROOT")))
			ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
			defer cancel()
			var polls, beats, reports atomic.Int32
			var recoveries atomic.Int32
			var offlineUntil atomic.Int64
			var lost, inventoryInterrupted atomic.Bool
			operator := make(chan *reviewPlane, 1)
			ready := make(chan struct{})
			provider := modelsim.Handler(func(req modelsim.Request) modelsim.Reply {
				reply := sumScenario(req)
				if mode == "wait-and-retry" && reply.Call != nil && reply.Call.ID == "sum" {
					reply.Delay = 1600 * time.Millisecond
				}
				if mode == "separate-outages" && reply.Call != nil && reply.Call.ID == "sum" {
					select {
					case <-ready:
					case <-ctx.Done():
					}
				}
				return reply
			})
			p := reviewWithWorker(t, provider, func(real http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/worker/v1/outstanding":
						if mode == "cancel-after-transfer" && lost.Load() && inventoryInterrupted.CompareAndSwap(false, true) {
							http.Error(w, "inventory unavailable", 503)
							return
						}
					case "/worker/v1/heartbeat":
						if polls.Load() > 0 {
							beats.Add(1)
						}
						if time.Now().UnixNano() < offlineUntil.Load() {
							http.Error(w, "offline", 503)
							return
						}
					case "/worker/v1/recover":
						recoveries.Add(1)
					case "/worker/v1/complete":
						reports.Add(1)
					case "/worker/v1/next":
						n := polls.Add(1)
						switch mode {
						case "reconnect":
							// Outlast the healthy reporting budget, but stay within
							// the original Sandbox's lease plus recovery window.
							if n == 1 {
								offlineUntil.Store(time.Now().Add(1100 * time.Millisecond).UnixNano())
							}
							if time.Now().UnixNano() < offlineUntil.Load() {
								http.Error(w, "offline", 503)
								return
							}
						case "wait-and-retry":
							if n%2 == 0 {
								http.Error(w, "busy", 503)
								return
							}
						case "separate-outages":
							// Three groups of 7 retries cost at least 1.26 s in
							// total. Each is separated by a healthy empty reply.
							if n < 24 && n%8 != 0 {
								http.Error(w, "busy", 503)
								return
							}
							if n == 24 {
								close(ready)
							}
						case "incomplete":
							// After a transport failure a complete but invalid
							// reply must not be mistaken for a healthy empty poll.
							if n <= 4 {
								http.Error(w, "busy", 503)
								return
							}
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, "{}")
							return
						case "outage", "stall", "long-backoff":
							if mode == "stall" && n > 1 {
								_, _ = io.Copy(io.Discard, r.Body)
								<-r.Context().Done()
								return
							}
							http.Error(w, "unavailable", 503)
							return
						default:
							if !lost.Load() {
								saved := httptest.NewRecorder()
								real.ServeHTTP(saved, r)
								var next workerapi.Continuation
								if saved.Code != 200 || json.Unmarshal(saved.Body.Bytes(), &next) != nil {
									t.Errorf("handoff: %d %s", saved.Code, saved.Body.String())
								}
								if next.Lease == nil {
									w.WriteHeader(saved.Code)
									_, _ = w.Write(saved.Body.Bytes())
									return
								}
								lost.Store(true)
								if mode == "cancel-after-transfer" {
									plane := <-operator
									end := <-plane.requestCancel(t, next.Lease.AgentRunID)
									if end.State != "cancelled" {
										t.Errorf("cancel during handoff: %+v", end)
									}
								}
								time.Sleep(350 * time.Millisecond)
								http.Error(w, "lost response", 503)
								return
							}
							if mode == "unreachable-after-transfer" {
								http.Error(w, "unavailable", 503)
								return
							}
						}
					}
					real.ServeHTTP(w, r)
				})
			})
			operator <- p
			c := createConversation(t, p.api)
			run := submitMessage(t, c, "[13,5,-2]")
			retry := 60 * time.Millisecond
			if mode == "long-backoff" {
				retry = time.Minute
			}
			node, err := worker.New(worker.Config{API: p.worker, SupervisorSocket: fixture.socketPath, ProfileIdentity: identity, ReportTimeout: time.Second, RetryInterval: retry})
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := node.RunOnce(ctx)
			t.Logf("%s: polls=%d heartbeats=%d reports=%d err=%v", mode, polls.Load(), beats.Load(), reports.Load(), err)
			if err != nil || !claimed || ctx.Err() != nil || beats.Load() < 1 {
				t.Fatal("unbounded retry or premature failure")
			}
			if mode == "long-backoff" {
				if polls.Load() != 1 {
					t.Fatal("retry beyond the reporting deadline")
				}
			} else if polls.Load() < 2 {
				t.Fatal("missing retry")
			}
			if mode == "incomplete" && polls.Load() != 5 {
				t.Fatal("malformed response was retried")
			}
			if (mode == "lost-transfer" || mode == "unreachable-after-transfer" || mode == "cancel-after-transfer") && !lost.Load() {
				t.Fatal("test did not interrupt a committed handoff")
			}
			if mode == "reconnect" && recoveries.Load() == 0 {
				t.Fatal("the original Sandbox was never recovered")
			}
			if capacity, err := p.worker.Capacity(ctx); err != nil || capacity.Occupied != 0 {
				t.Fatalf("leaked reservation: %+v %v", capacity, err)
			}
			if mode == "cancel-after-transfer" {
				end := waitForState(t, p.api, run.ID, "cancelled")
				if end.Reason != "operator_cancelled" || reports.Load() != 1 || end.ExecutionNS == 0 || !inventoryInterrupted.Load() {
					t.Fatalf("cancelled handoff: %+v", end)
				}
			} else if mode == "outage" || mode == "stall" || mode == "incomplete" || mode == "long-backoff" || mode == "unreachable-after-transfer" {
				end := waitForState(t, p.api, run.ID, "failed")
				if end.Reason != "worker_lost" || reports.Load() != 1 || end.ExecutionNS == 0 {
					t.Fatalf("uncertain handoff: %+v", end)
				}
			} else {
				end := waitForState(t, p.api, run.ID, "succeeded")
				if end.ToolCalls != 2 || reports.Load() != 2 || answer(t, c) != "总和为 16" {
					t.Fatalf("continuation: %+v", end)
				}
			}
			assertNoResourceCgroups(t)
		})
	}
}
