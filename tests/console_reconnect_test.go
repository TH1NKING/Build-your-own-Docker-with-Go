package workspace_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// Interrupt the real stream once, immediately after the durable waiting
// event. The Worker is still offline when EventSource resumes with that ID.
func disconnectWaiting(t *testing.T, origin string, beforeMessages <-chan func()) (string, <-chan string) {
	t.Helper()
	target, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	resumed := make(chan string, 1)
	var cut atomic.Bool
	var cursor atomic.Value
	proxy.ModifyResponse = func(res *http.Response) error {
		if strings.HasSuffix(res.Request.URL.Path, "/events") && res.StatusCode == 200 {
			if id := res.Request.Header.Get("Last-Event-ID"); id != "" && id == cursor.Load() {
				select {
				case resumed <- id:
				default:
				}
			}
		}
		return nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/messages") {
			select {
			case hold := <-beforeMessages:
				hold()
			default:
			}
		}
		if !strings.HasSuffix(r.URL.Path, "/events") || cut.Swap(true) {
			proxy.ServeHTTP(w, r)
			return
		}
		request, err := http.NewRequestWithContext(r.Context(), "GET", origin+r.URL.RequestURI(), nil)
		if err != nil {
			t.Error(err)
			return
		}
		res, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Error(err)
			return
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Errorf("initial SSE: HTTP %d", res.StatusCode)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		lines := bufio.NewScanner(res.Body)
		var id string
		var event observedEvent
		for lines.Scan() {
			line := lines.Text()
			fmt.Fprintln(w, line)
			if value, ok := strings.CutPrefix(line, "id: "); ok {
				id = value
			}
			if value, ok := strings.CutPrefix(line, "data: "); ok {
				if err := json.Unmarshal([]byte(value), &event); err != nil {
					t.Error(err)
					return
				}
			}
			if line == "" {
				if event.Type == "waiting" {
					cursor.Store(id)
					return
				}
				_ = http.NewResponseController(w).Flush()
			}
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, resumed
}
