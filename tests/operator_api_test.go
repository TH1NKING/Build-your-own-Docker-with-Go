package workspace_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

func startOperator(t *testing.T, binary, database, provider string) (string, func()) {
	t.Helper()
	cert, key, _ := controlPlaneCertificate(t)
	api, _, stop := launchPlane(t, binary, database, provider, cert, key, "127.0.0.1:0", "127.0.0.1:0")
	return api, stop
}

func launchPlane(t *testing.T, binary, database, provider, cert, key, operatorAddr, workerAddr string, extra ...string) (string, string, func()) {
	t.Helper()
	args := []string{"--listen=" + workerAddr, "--operator-listen=" + operatorAddr, "--tls-cert", cert, "--tls-key", key}
	// testing cancels t.Context before running cleanup callbacks. Keep the
	// Control Plane alive until the Worker has finished polling and shut down.
	cmd := exec.Command(binary, append(args, extra...)...)
	cmd.Stderr = os.Stderr
	cmd.Env = append(migrationEnvironment(database), "AGENT_MODEL_BASE_URL="+provider+"/v1", "AGENT_MODEL_NAME=test", "AGENT_MODEL_CREDENTIAL=")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ready := make(chan string, 1)
	var workerURL string
	go func() {
		defer close(done)
		lines := bufio.NewScanner(pipe)
		for lines.Scan() {
			if address, ok := strings.CutPrefix(lines.Text(), "Worker API listening on "); ok {
				workerURL = address
			}
			if address, ok := strings.CutPrefix(lines.Text(), "Operator API listening on "); ok {
				ready <- address
			}
		}
		_ = cmd.Wait()
	}()
	halt := func() { _ = cmd.Process.Kill(); <-done }
	t.Cleanup(halt)
	select {
	case origin := <-ready:
		return origin + "/operator/v1", workerURL, halt
	case <-done:
		t.Fatal("Control Plane exited at startup")
	case <-time.After(10 * time.Second):
		t.Fatal("Operator API did not start")
	}
	return "", "", nil
}

func operatorRequest(t *testing.T, method, url, body string, want int, target any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s: HTTP %d, want %d: %s", method, url, resp.StatusCode, want, data)
	}
	if target != nil {
		if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOperatorConversationsSurviveRestart(t *testing.T) {
	_, db := workerCredentialStore(t)
	binary := buildControlPlane(t)
	provider := httptest.NewServer(modelsim.Handler(func(req modelsim.Request) modelsim.Reply { return modelsim.Reply{Content: "received"} }))
	defer provider.Close()
	api, stop := startOperator(t, binary, db, provider.URL)
	for _, asset := range []string{"/", "/console.css", "/console.js"} {
		resp, err := http.Get(strings.TrimSuffix(api, "/operator/v1") + asset)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Security-Policy") == "" {
			t.Errorf("console asset %s: HTTP %d", asset, resp.StatusCode)
		}
	}
	for _, external := range []string{"Origin", "Host"} {
		req, err := http.NewRequestWithContext(t.Context(), "POST", api+"/conversations", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if external == "Host" {
			req.Host = "external.example"
		} else {
			req.Header.Set("Origin", "https://external.example")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("foreign %s: HTTP %d", external, resp.StatusCode)
		}
	}
	type conversation struct{ ID, Title string }
	var c, other conversation
	operatorRequest(t, "POST", api+"/conversations", `{"title":"数据分析"}`, 201, &c)
	operatorRequest(t, "POST", api+"/conversations", `{}`, 201, &other)
	if c.ID == "" || c.ID == other.ID || c.Title != "数据分析" {
		t.Fatalf("unexpected conversations: %+v %+v", c, other)
	}
	messages := "/conversations/" + c.ID + "/messages"
	var run struct{ ID string }
	operatorRequest(t, "POST", api+messages, `{"content":"[12, -3]"}`, 202, &run)
	waitForState(t, api, run.ID, "succeeded")
	operatorRequest(t, "POST", api+messages, `{"role":"assistant","content":"injected"}`, 400, nil)
	operatorRequest(t, "POST", api+messages, `{"content":"   "}`, 400, nil)
	stop()
	api, _ = startOperator(t, binary, db, provider.URL)
	var list []conversation
	operatorRequest(t, "GET", api+"/conversations", "", 200, &list)
	if len(list) != 2 || list[0] != other || list[1] != c {
		t.Fatalf("history: %+v", list)
	}
	var restored conversation
	operatorRequest(t, "GET", api+"/conversations/"+c.ID, "", 200, &restored)
	if restored != c {
		t.Errorf("restored: %+v", restored)
	}
	var history []struct{ Role, Content string }
	operatorRequest(t, "GET", api+messages, "", 200, &history)
	if len(history) != 2 || history[1].Role != "assistant" || history[1].Content != "received" || history[0].Role != "user" || history[0].Content != "[12, -3]" {
		t.Fatalf("messages: %+v", history)
	}
	operatorRequest(t, "GET", api+"/conversations/"+other.ID+"/messages", "", 200, &history)
	if history == nil || len(history) != 0 {
		t.Errorf("empty history: %#v", history)
	}
	operatorRequest(t, "GET", api+"/conversations/unknown/messages", "", 404, nil)
	operatorRequest(t, "POST", api+"/conversations/unknown/messages", `{"content":"unknown"}`, 404, nil)
}
