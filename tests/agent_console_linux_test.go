//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
	"github.com/jackc/pgx/v5"
)

// Manual and browser acceptance share the same Linux process fixture.
// Delays leave enough time to inspect a live stream and refresh mid-Run.
func TestAgentConsoleDemo(t *testing.T) {
	port := os.Getenv("AGENT_TEST_DRIVER_PORT")
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		last := r.Messages[len(r.Messages)-1]
		if last.Role == "user" {
			if port != "" && last.Content == "two tabs" {
				return modelsim.Reply{Content: "preview until cancellation", Delay: 30 * time.Second}
			}
			var values []int
			if json.Unmarshal([]byte(last.Content), &values) != nil || values == nil {
				return modelsim.Reply{Content: "本地演示接受 JSON 整数数组，例如 [9, -2, 15]。"}
			}
		}
		reply := sumScenario(r)
		reply.Delay = 350 * time.Millisecond
		if last.ToolCallID == "save" {
			reply.Delay = 1400 * time.Millisecond
		}
		return reply
	})
	origin := strings.TrimSuffix(lab.api, "/operator/v1")
	fmt.Printf("AGENT_CONSOLE_URL=%s/\n", origin)
	if port != "" {
		browserAcceptance(t, origin, port, lab)
		lab.cleaned(t)
		fmt.Println("AGENT_BROWSER_PASS")
		return
	}
	lab.startWorker()
	fmt.Println("Submit a JSON integer array. Press Enter in this terminal to stop the disposable demo (30 minute limit).")
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	defer signal.Stop(stop)
	if tty, err := os.Open("/dev/tty"); err == nil {
		defer tty.Close()
		go func() {
			var buf [1]byte
			if n, _ := tty.Read(buf[:]); n > 0 {
				stop <- os.Interrupt
			}
		}()
	}
	select {
	case <-stop:
	case <-time.After(30 * time.Minute):
	}
}

// ChromeDriver runs as the invoking operator, outside the privileged fixture.
// Use the browser's element and navigation commands for all operator actions.
func browserAcceptance(t *testing.T, origin, port string, lab *agentLab) {
	t.Helper()
	beforeMessages := make(chan func(), 1)
	origin, resumed := disconnectWaiting(t, origin, beforeMessages)
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		t.Fatal(err)
	}
	base := "http://127.0.0.1:" + port
	client := &http.Client{Timeout: 25 * time.Second}
	command := func(method, path string, payload any) json.RawMessage {
		t.Helper()
		var body io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			body = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		if err != nil || response.StatusCode != 200 {
			t.Fatalf("WebDriver %s: HTTP %d %v %s", path, response.StatusCode, err, data)
		}
		var envelope struct{ Value json.RawMessage }
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Value
	}
	var session struct {
		ID string `json:"sessionId"`
	}
	caps := map[string]any{"browserName": "chrome", "goog:chromeOptions": map[string]any{
		"args": []string{"--headless=new", "--window-size=1400,920", "--disable-dev-shm-usage", "--lang=zh-CN"}}}
	data := command("POST", "/session", map[string]any{"capabilities": map[string]any{"alwaysMatch": caps}})
	if json.Unmarshal(data, &session) != nil || session.ID == "" {
		t.Fatal("Chrome did not start")
	}
	base += "/session/" + session.ID
	defer command("DELETE", "", struct{}{})
	inspect := func(expression string) string {
		return string(command("POST", "/execute/sync", map[string]any{"script": "return " + expression, "args": []any{}}))
	}
	wait := func(expression string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for inspect(expression) != "true" {
			if time.Now().After(deadline) {
				t.Fatalf("browser waiting for %s, page: %s", expression, inspect("document.body.innerText"))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	element := func(selector string) string {
		var entry map[string]string
		value := command("POST", "/element", map[string]string{"using": "css selector", "value": selector})
		if err := json.Unmarshal(value, &entry); err != nil {
			t.Fatal(err)
		}
		return "/element/" + entry["element-6066-11e4-a52e-4f735466cecf"]
	}
	click := func(selector string) { command("POST", element(selector)+"/click", struct{}{}) }
	submit := func(data string) {
		wait("!document.querySelector('#prompt').disabled && !document.querySelector('#send').disabled")
		command("POST", element("#prompt")+"/value", map[string]string{"text": data})
		click("#send")
	}
	command("POST", "/url", map[string]string{"url": origin})
	wait("!!document.querySelector('.welcome')")
	click("#new")
	wait("!!document.querySelector('nav a[aria-current]')")
	for i, values := range [][]int{{7, -4, 19, 2}, {100, -27, 5}} {
		raw, _ := json.Marshal(values)
		expected := 0
		for _, n := range values {
			expected += n
		}
		submit(string(raw))
		if i == 0 {
			wait("document.querySelector('#status').innerText === '重新连接中'")
			select {
			case id := <-resumed:
				t.Logf("Chrome reconnected at Last-Event-ID %s", id)
			case <-time.After(12 * time.Second):
				t.Fatal("EventSource did not reconnect at the last waiting event")
			}
			wait("document.querySelector('#status').innerText === '等待 Worker'")
			lab.startWorker()
		}
		wait("document.querySelector('details:last-of-type ol')?.innerText.includes('收到执行结果') === true")
		command("POST", "/refresh", struct{}{})
		wait(fmt.Sprintf("document.querySelectorAll('.assistant .content').length === %d", i+1))
		if got := inspect("Array.from(document.querySelectorAll('.assistant .content')).at(-1).textContent"); got != strconv.Quote("总和为 "+strconv.Itoa(expected)) {
			t.Fatalf("browser input=%s: got %s", raw, got)
		}
		t.Logf("Chrome: %s -> %d after refresh", raw, expected)
	}
	submit("[11,22]")
	wait("document.querySelector('details:last-of-type ol')?.innerText.includes('收到执行结果') === true")
	click("#cancel")
	wait("document.querySelector('#status').innerText === '已取消'")
	command("POST", "/refresh", struct{}{})
	wait("document.querySelector('#status').innerText === '已取消' && document.querySelectorAll('.assistant').length === 2")

	// Tab A has received /runs. Pause its /messages until tab B has submitted
	// a Run in the same Conversation. Both tabs must see a cancellable Run.
	click("#new")
	wait("!!document.querySelector('.welcome') && location.hash.length > 1")
	var url, first string
	var second struct{ Handle string }
	if json.Unmarshal(command("GET", "/url", nil), &url) != nil ||
		json.Unmarshal(command("GET", "/window", nil), &first) != nil ||
		json.Unmarshal(command("POST", "/window/new", map[string]string{"type": "tab"}), &second) != nil || second.Handle == "" {
		t.Fatal("could not create a second tab")
	}
	switchTab := func(handle string) { command("POST", "/window", map[string]string{"handle": handle}) }
	switchTab(second.Handle)
	command("POST", "/url", map[string]string{"url": url})
	wait("!!document.querySelector('.welcome')")
	switchTab(first)
	reading := make(chan struct{})
	hold, release := context.WithCancel(t.Context())
	defer release()
	beforeMessages <- func() { close(reading); <-hold.Done() }
	command("POST", "/refresh", struct{}{})
	select {
	case <-reading:
	case <-time.After(10 * time.Second):
		t.Fatal("refresh did not request Messages")
	}
	switchTab(second.Handle)
	submit("two tabs")
	wait("document.querySelector('.preview')?.textContent.includes('preview') === true")
	storedPreview := inspect("Object.values(sessionStorage).some(value => value.includes('preview'))")
	switchTab(first)
	release()
	wait("document.querySelector('.user .content')?.textContent === 'two tabs'")
	wait("!!document.querySelector('details[open]') && !document.querySelector('#cancel').hidden && document.querySelector('#status').innerText === '模型生成中'")
	t.Log("Chrome: restored the active Run submitted between the two history reads")
	click("#cancel")
	wait("document.querySelector('#status').innerText === '已取消'")
	switchTab(second.Handle)
	wait("document.querySelector('#status').innerText === '已取消'")
	command("POST", "/refresh", struct{}{})
	wait("document.querySelector('#status').innerText === '已取消'")
	click("summary")
	wait("document.querySelector('details ol').innerText.includes('已取消')")
	if storedPreview != "false" || inspect("document.body.innerText.includes('preview')") != "false" {
		t.Fatal("replayed a discarded preview after cancellation")
	}

	// Existing T18 installations can have user Messages that predate Runs.
	c := createConversation(t, lab.api)
	id := strings.TrimPrefix(c, lab.api+"/conversations/")
	db, err := pgx.Connect(t.Context(), lab.db)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(context.Background())
	if _, err := db.Exec(t.Context(), `INSERT INTO control_plane.messages(conversation_id,role,content) VALUES ($1,'user','before Runs')`, id); err != nil {
		t.Fatal(err)
	}
	command("POST", "/url", map[string]string{"url": origin + "/#" + id})
	wait("document.querySelector('.user .content')?.textContent === 'before Runs' && document.querySelector('#status').innerText === '就绪'")
	t.Log("Chrome: restored a pre-Run Message without inventing a Run")
}
