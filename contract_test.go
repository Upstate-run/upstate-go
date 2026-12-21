package upstate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http/httptest"
	"os"
	"regexp"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/report.json")

var (
	timeRe = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`)
	uuidRe = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,64}$`)
	hostRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,64}$`)
)

// TestRealReportsMeetTheContract sends real reports and checks them against the limits of
// the app-health contract (the "App reports" section of the app-health contract).
func TestRealReportsMeetTheContract(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	r := httptest.NewRequest("GET", "/orders/5", nil)
	r.Header.Set("X-Request-Id", "rid_5")
	Notify(errors.New("order 5 failed"), r)
	Notify(errors.New("background failed"), nil)
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, report := range f.received() {
		checkReport(t, report)
	}
}

func checkReport(t *testing.T, report map[string]any) {
	t.Helper()
	if report["schema"] != float64(1) {
		t.Errorf("schema = %v", report["schema"])
	}
	rep := report["reporter"].(map[string]any)
	if n := len(rep["name"].(string)); n < 1 || n > 40 {
		t.Errorf("reporter name length %d", n)
	}
	if !hostRe.MatchString(report["hostname"].(string)) || len(report["version"].(string)) > 128 || !uuidRe.MatchString(report["batch_id"].(string)) {
		t.Errorf("envelope = %v", report)
	}
	items := report["errors"].([]any)
	if len(items) == 0 || len(items) > 100 {
		t.Errorf("errors = %d", len(items))
	}
	for _, raw := range items {
		it := raw.(map[string]any)
		if k := it["kind"]; k != "request" && k != "job" {
			t.Errorf("kind = %v", k)
		}
		if n := len(it["class"].(string)); n < 1 || n > 200 {
			t.Errorf("class length %d", n)
		}
		if len(it["message"].(string)) > 1024 || !timeRe.MatchString(it["at"].(string)) {
			t.Errorf("message/at = %v / %v", it["message"], it["at"])
		}
		frames, _ := it["frames"].([]any)
		if len(frames) > 40 {
			t.Errorf("frames = %d", len(frames))
		}
		for _, fr := range frames {
			fm := fr.(map[string]any)
			if n := len(fm["path"].(string)); n < 1 || n > 200 {
				t.Errorf("path length %d", n)
			}
			if _, ok := fm["in_app"].(bool); !ok {
				t.Errorf("in_app = %v", fm["in_app"])
			}
			if fn, ok := fm["fn"].(string); ok && (len(fn) < 1 || len(fn) > 200) {
				t.Errorf("fn length %d", len(fn))
			}
		}
		ctx, _ := it["context"].(map[string]any)
		allowed := map[string]bool{"route": true, "method": true, "status": true, "user_agent_class": true, "controller_action": true, "worker": true, "queue_wait_ms": true, "request_id": true}
		for key := range ctx {
			if !allowed[key] {
				t.Errorf("context key %q is not on the contract's allowlist", key)
			}
		}
		if body, _ := json.Marshal(ctx); len(body) > 2048 {
			t.Errorf("context is %d bytes", len(body))
		}
	}
}

// TestPayloadMatchesFixture keeps testdata/report.json, which the server's ingest test posts
// to the real endpoint, equal to what the reporter builds. Run `go test -update` to rewrite it.
func TestPayloadMatchesFixture(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	b := &batch{
		id: "6f1c0a52-3d0e-4c57-9a63-0b8f1d2e7a44",
		errors: []errItem{{
			Kind: "request", Class: "runtime.Error", Message: "runtime error: invalid memory address or nil pointer dereference",
			At: "2026-12-19T10:15:00Z", Count: 2,
			Frames: []frame{
				{Path: "handlers/orders.go", Line: 42, Fn: "handlers.(*Server).showOrder", InApp: true},
				{Path: "gem:std", Line: 2322, Fn: "http.HandlerFunc.ServeHTTP", InApp: false},
			},
			Context: map[string]any{"route": "/orders/{id}", "method": "GET", "status": 500, "user_agent_class": "browser", "request_id": "req-8f2c"},
		}, {
			Kind: "job", Class: "*fs.PathError", Message: "open /srv/data: no such file or directory", At: "2026-12-19T10:15:01Z",
			Frames: []frame{{Path: "jobs/sync.go", Line: 17, Fn: "jobs.Sync", InApp: true}},
		}},
		dropped: 0,
	}
	var got bytes.Buffer
	enc := json.NewEncoder(&got)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c.payload(b)); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	_ = json.Unmarshal(got.Bytes(), &decoded)
	checkReport(t, decoded)
	if *update {
		if err := os.WriteFile("testdata/report.json", got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/report.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got.Bytes()) {
		t.Fatalf("testdata/report.json is out of date; run `go test -update`.\nwant:\n%s\ngot:\n%s", want, got.Bytes())
	}
}
