package upstate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReportBodyAndHeaders(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.Role = "web" })
	Notify(errors.New("boom"), nil)
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	reports := f.received()
	if len(reports) != 1 {
		t.Fatalf("reports = %d", len(reports))
	}
	body := reports[0]
	reporter := body["reporter"].(map[string]any)
	if body["schema"] != float64(1) || reporter["name"] != "upstate-go" || reporter["version"] != Version ||
		body["hostname"] != "web-0123456789ab" || body["version"] != "abc1234" || body["role"] != "web" {
		t.Errorf("body = %v", body)
	}
	if id, _ := body["batch_id"].(string); len(id) != 36 {
		t.Errorf("batch_id = %v", body["batch_id"])
	}
	if body["dropped"].(map[string]any)["errors"] != float64(0) {
		t.Errorf("dropped = %v", body["dropped"])
	}
	h := f.headers[0]
	if h.Get("Authorization") != "Bearer test-token" || h.Get("User-Agent") != "upstate-go/"+Version ||
		h.Get("Content-Encoding") != "gzip" || h.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", h)
	}
}

func TestRetryAfterServerErrorResendsTheSameBatchId(t *testing.T) {
	f := newFake(t)
	f.status = func(n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusAccepted
	}
	c := configure(t, f)
	Notify(errors.New("retry me"), nil)
	if err := Flush(context.Background()); err == nil {
		t.Fatal("a 503 is not delivered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := Flush(ctx); err != nil { // waits out the short backoff
		t.Fatal(err)
	}
	reports := f.received()
	if len(reports) != 2 || reports[0]["batch_id"] != reports[1]["batch_id"] {
		t.Fatalf("a retry resends the same batch id: %v", reports)
	}
	if c.queued() != 0 {
		t.Fatal("queue should be empty")
	}
}

func TestTransportErrorKeepsTheBatchForARetry(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	Notify(errors.New("keep me"), nil)
	url := f.URL
	f.Close()
	if err := Flush(context.Background()); err == nil {
		t.Fatal("transport error expected")
	}
	if len(c.pending) != 1 {
		t.Fatalf("pending = %d, the batch must be held", len(c.pending))
	}
	_ = url
}

func TestTooLargeIsSplitIntoHalvesWithNewIds(t *testing.T) {
	f := newFake(t)
	f.status = func(n int) int {
		if n == 1 {
			return http.StatusRequestEntityTooLarge
		}
		return http.StatusAccepted
	}
	configure(t, f)
	for i := 0; i < 4; i++ {
		Notify(fmt.Errorf("e%d", i), nil)
	}
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	reports := f.received()
	if len(reports) != 3 {
		t.Fatalf("reports = %d", len(reports))
	}
	seen := map[any]bool{}
	for _, r := range reports {
		seen[r["batch_id"]] = true
	}
	if len(seen) != 3 {
		t.Errorf("each half gets its own batch id: %v", seen)
	}
	if got := len(reports[1]["errors"].([]any)) + len(reports[2]["errors"].([]any)); got != 4 {
		t.Errorf("halves carry %d errors", got)
	}
}

func TestInvalidReportIsDroppedNotRetried(t *testing.T) {
	f := newFake(t)
	f.status = func(int) int { return http.StatusUnprocessableEntity }
	c := configure(t, f)
	Notify(errors.New("bad"), nil)
	if err := Flush(context.Background()); err == nil {
		t.Fatal("Flush must say the reports were rejected and dropped")
	}
	if len(f.received()) != 1 || len(c.pending) != 0 || c.queued() != 0 {
		t.Fatal("the batch must be dropped")
	}
}

func TestUnauthorizedStopsUntilRestart(t *testing.T) {
	f := newFake(t)
	f.status = func(int) int { return http.StatusUnauthorized }
	c := configure(t, f)
	Notify(errors.New("one"), nil)
	_ = Flush(context.Background())
	Notify(errors.New("two"), nil)
	_ = Flush(context.Background())
	if !c.stopped.Load() || len(f.received()) != 1 || c.queued() != 0 {
		t.Fatalf("stopped=%v sent=%d queued=%d", c.stopped.Load(), len(f.received()), c.queued())
	}
}

func TestReportingDisabledPausesAndTurnsAutoOff(t *testing.T) {
	f := newFake(t)
	f.status = func(int) int { return http.StatusForbidden }
	c := configure(t, f, func(o *Options) { o.Errors = ErrorsAuto; o.settingsFirst = time.Hour })
	c.mode.Store(int32(modeDetails))
	Notify(errors.New("one"), nil)
	_ = Flush(context.Background())
	if c.enabled() {
		t.Fatal("a 403 turns auto reporting off until the next settings check")
	}
	if wait := time.Until(time.Unix(0, c.notBefore.Load())); wait < 9*time.Minute {
		t.Fatalf("pause = %v", wait)
	}
}

func TestFlushHonoursItsContext(t *testing.T) {
	slow := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-slow }))
	defer srv.Close()
	defer close(slow)
	f := &fakeUpstate{Server: srv}
	configure(t, f)
	Notify(errors.New("slow"), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := Flush(ctx); err == nil {
		t.Fatal("expected a deadline error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("Flush ignored its context")
	}
}

func TestBackgroundSenderSendsOnTheInterval(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.flushEvery = 20 * time.Millisecond })
	Notify(errors.New("background"), nil)
	waitFor(t, "the background send", func() bool { return len(f.errorsOf()) == 1 })
}

func TestBackgroundSenderSendsAtFiftyQueued(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	for i := 0; i < flushAt; i++ {
		Notify(fmt.Errorf("e%d", i), nil)
	}
	waitFor(t, "the send at 50 items", func() bool { return len(f.errorsOf()) == flushAt })
}
