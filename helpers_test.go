package upstate

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

const testModule = "github.com/Upstate-run/upstate-go"

// fakeUpstate records the report bodies it receives and answers as told.
type fakeUpstate struct {
	*httptest.Server
	mu       sync.Mutex
	reports  []map[string]any
	headers  []http.Header
	asked    []http.Header // settings requests
	queries  []string      // and their query strings
	status   func(n int) int
	settings string
}

func newFake(t *testing.T) *fakeUpstate {
	t.Helper()
	f := &fakeUpstate{status: func(int) int { return http.StatusAccepted }, settings: `{"errors":"details","check_after":300}`}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/ingest/v1/app-reports/settings" {
			f.asked = append(f.asked, r.Header.Clone())
			f.queries = append(f.queries, r.URL.RawQuery)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, f.settings)
			return
		}
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				w.WriteHeader(400)
				return
			}
			body = zr
		}
		var payload map[string]any
		_ = json.NewDecoder(body).Decode(&payload)
		f.reports = append(f.reports, payload)
		f.headers = append(f.headers, r.Header.Clone())
		status := f.status(len(f.reports))
		switch status {
		case 429, 503:
			w.Header().Set("Retry-After", "0")
		case 403:
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"code":"reporting_disabled"}}`)
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeUpstate) received() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.reports...)
}

// errorsOf returns every error item received, across all requests.
func (f *fakeUpstate) errorsOf() []map[string]any {
	var out []map[string]any
	for _, report := range f.received() {
		list, _ := report["errors"].([]any)
		for _, item := range list {
			out = append(out, item.(map[string]any))
		}
	}
	return out
}

// configure installs a client that reports to the fake, forced on and never on a timer.
func configure(t *testing.T, f *fakeUpstate, mutate ...func(*Options)) *client {
	t.Helper()
	opts := Options{
		Token: "test-token", URL: f.URL, Errors: ErrorsOn, Module: testModule,
		Revision: "abc1234", Hostname: "web-0123456789ab",
		flushEvery: time.Hour, retryBase: time.Millisecond, settingsFirst: time.Hour,
	}
	for _, m := range mutate {
		m(&opts)
	}
	Configure(opts)
	t.Cleanup(func() {
		if c := defaultClient.Swap(nil); c != nil {
			c.close()
		}
	})
	return current()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// idleClient is enabled but runs no background goroutines, so a test drives the queue itself.
func idleClient(t *testing.T) *client {
	t.Helper()
	t.Setenv("UPSTATE_HEALTH_TOKEN", "")
	c := newClient(Options{Errors: ErrorsOn, Module: testModule})
	c.token = "test-token"
	return c
}
