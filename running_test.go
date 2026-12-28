package upstate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func named(header http.Header) [3]string {
	return [3]string{header.Get("Upstate-Process"), header.Get("Upstate-Version"), header.Get("Upstate-Booted-At")}
}

func (f *fakeUpstate) checks() []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]http.Header(nil), f.asked...)
}

func TestASecondEarlyCheckNamesTheProcess(t *testing.T) {
	f := newFake(t)
	started := processStart
	processStart = time.Now()
	t.Cleanup(func() { processStart = started })
	configure(t, f, func(o *Options) {
		o.Errors, o.Role, o.Revision = ErrorsAuto, "worker", "4f2c9d1"
		o.settingsFirst, o.identityAfter = 5*time.Millisecond, 200*time.Millisecond
	})

	waitFor(t, "the second check", func() bool { return len(f.checks()) == 2 })
	checks := f.checks()
	if named(checks[0]) != [3]string{} {
		t.Fatalf("the first check named the process: %v", named(checks[0]))
	}
	got := named(checks[1])
	if got[0] != "worker" || got[1] != "4f2c9d1" || got[2] != processStart.UTC().Format(time.RFC3339) {
		t.Fatalf("named %v", got)
	}
}

func TestWhoIsNamed(t *testing.T) {
	started, served := processStart, servedRequest.Load()
	processStart = time.Now().Add(-time.Hour)
	t.Cleanup(func() { processStart = started; servedRequest.Store(served) })

	header := func(change func(*Options)) [3]string {
		o := Options{Token: "t", Errors: ErrorsOff, Revision: "v1"}
		change(&o)
		c := newClient(o)
		defer c.close()
		h := http.Header{}
		c.nameRun(h)
		return named(h)
	}
	nobody := [3]string{}

	// A command of the same program: it serves nothing and has no Role.
	servedRequest.Store(false)
	if got := header(func(*Options) {}); got != nobody {
		t.Errorf("a one-off was named: %v", got)
	}
	if got := header(func(o *Options) { o.Role = "job" }); got[0] != "job" {
		t.Errorf("a configured Role was not named: %v", got)
	}

	Middleware(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/up", nil))
	if got := header(func(*Options) {}); got[0] != "web" || got[1] != "v1" {
		t.Errorf("a web process was not named: %v", got)
	}

	for name, change := range map[string]func(*Options){
		"an unknown version":      func(o *Options) { o.Revision = "unknown" },
		"a version with a space":  func(o *Options) { o.Revision = "v1 rc" },
		"a version with newlines": func(o *Options) { o.Revision = "v1\r\nX: y" },
		"a role with a space":     func(o *Options) { o.Role = "a b" },
	} {
		if got := header(change); got != nobody {
			t.Errorf("%s was sent: %v", name, got)
		}
	}
}

// Upstate counts a process named in the query as part of the app, so the query follows the
// same rule as the headers.
func TestSettingsRequestNamesOnlyADeclaredProcess(t *testing.T) {
	started, served := processStart, servedRequest.Load()
	t.Cleanup(func() { processStart = started; servedRequest.Store(served) })
	processStart = time.Now().Add(-time.Hour)
	servedRequest.Store(false)

	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		w.Write([]byte(`{"errors":"off"}`))
	}))
	defer server.Close()

	ask := func(role string) {
		c := newClient(Options{Token: "t", URL: server.URL, Errors: ErrorsOff, Role: role})
		defer c.close()
		c.fetchSettings(context.Background())
	}

	ask("")
	ask("worker")
	markServed()
	ask("")
	// A command that runs and exits, though it has a Role.
	processStart = time.Now()
	ask("migration")

	if want := []string{"", "process=worker", "process=web", ""}; !slices.Equal(queries, want) {
		t.Fatalf("queries = %q, want %q", queries, want)
	}
}

// A first request that starts before the process is old enough and ends after it still leaves
// its early check.
func TestASlowFirstCheckKeepsTheEarlyOne(t *testing.T) {
	started := processStart
	processStart = time.Now()
	t.Cleanup(func() { processStart = started })

	asked := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		time.Sleep(600 * time.Millisecond)
		w.Write([]byte(`{"errors":"off","check_after":300}`))
	}))
	defer server.Close()

	c := newClient(Options{Token: "t", URL: server.URL,
		settingsFirst: 5 * time.Millisecond, identityAfter: 200 * time.Millisecond})
	defer c.close()

	for range 2 {
		select {
		case <-asked:
		case <-time.After(5 * time.Second):
			t.Fatal("no second check")
		}
	}
}

// A pushed report counts its process by the same rule as the settings check.
func TestAReportFromAnExcludedCommandCountsNoProcess(t *testing.T) {
	started, served := processStart, servedRequest.Load()
	t.Cleanup(func() { processStart = started; servedRequest.Store(served) })
	servedRequest.Store(false)

	payload := func(role string, age time.Duration) map[string]any {
		processStart = time.Now().Add(-age)
		c := newClient(Options{Token: "t", Errors: ErrorsOff, Role: role})
		defer c.close()
		return c.payload(&batch{})
	}

	for name, got := range map[string]map[string]any{
		"a role-less command": payload("", time.Hour),
		"a young command":     payload("migration", time.Second),
	} {
		if process, sent := got["process"]; !sent || process != nil || got["role"] == "" {
			t.Errorf("%s: process %v (sent %v), role %v", name, process, sent, got["role"])
		}
	}
	if got := payload("worker", time.Hour); got["process"] != "worker" {
		t.Errorf("a long-running worker: %v", got["process"])
	}
}
