package upstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// starting is a reporter as it is right after boot: it asks Upstate, which has not answered.
func starting(t *testing.T, f *fakeUpstate, mutate ...func(*Options)) *client {
	t.Helper()
	return configure(t, f, append([]func(*Options){func(o *Options) { o.Errors = ErrorsAuto }}, mutate...)...)
}

func messages(f *fakeUpstate) string {
	var out []string
	for _, item := range f.errorsOf() {
		out = append(out, item["message"].(string))
	}
	return strings.Join(out, "|")
}

func panicOnce(t *testing.T) {
	t.Helper()
	h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boot panic") }))
	defer func() {
		if recover() == nil {
			t.Fatal("the panic was swallowed")
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
}

func TestErrorsBeforeTheFirstAnswerAreSentOnceUpstateSaysOn(t *testing.T) {
	f := newFake(t)
	c := starting(t, f, func(o *Options) { o.settingsFirst = 50 * time.Millisecond })
	panicOnce(t)
	Notify(errors.New("early token=hunter2"), nil)
	NotifyContext(context.Background(), errors.New("early job"))
	NotifyRequest(errors.New("early framework"), RequestInfo{})
	if len(f.received()) != 0 {
		t.Fatal("sent before the answer")
	}
	// No Flush: the answer alone starts the send (the flush interval is an hour here).
	waitFor(t, "the held errors", func() bool { return len(f.errorsOf()) == 4 })
	got := messages(f)
	if !strings.Contains(got, "boot panic") || strings.Contains(got, "hunter2") {
		t.Fatalf("messages = %s", got)
	}
	if c.queued() != 0 || c.heldCount() != 0 {
		t.Fatal("left over")
	}
}

func TestHeldErrorsAreDroppedWhenUpstateSaysOffOrRefuses(t *testing.T) {
	for _, mode := range []string{"off", "rejected"} {
		f := newFake(t)
		c := starting(t, f)
		Notify(errors.New("early"), nil)
		if c.heldCount() != 1 {
			t.Fatal("not held")
		}
		c.setMode(modeOff)
		Notify(errors.New("later"), nil)
		if c.heldCount() != 0 || c.queued() != 0 {
			t.Fatalf("%s: still held", mode)
		}
		c.setMode(modeDetails) // turned on later: what was thrown away stays away
		if err := Flush(context.Background()); err != nil || len(f.received()) != 0 {
			t.Fatalf("%s: %v %v", mode, err, f.received())
		}
	}
}

func TestHeldErrorsExpireWhenTheSettingIsNotKnownInTime(t *testing.T) {
	f := newFake(t)
	c := starting(t, f, func(o *Options) { o.holdFor = 30 * time.Millisecond })
	Notify(errors.New("early"), nil)
	if c.heldCount() != 1 {
		t.Fatal("not held")
	}
	waitFor(t, "the held errors to be freed", func() bool { return c.heldCount() == 0 })
	Notify(errors.New("after the wait"), nil)
	c.setMode(modeDetails)
	if c.heldCount() != 0 || c.queued() != 0 {
		t.Fatal("kept past the wait")
	}
}

func TestAnExpiredBufferIsNotSentEvenBeforeItIsFreed(t *testing.T) {
	f := newFake(t)
	c := starting(t, f)
	Notify(errors.New("early"), nil)
	c.mu.Lock()
	c.holdUntil = time.Now().Add(-time.Second)
	c.mu.Unlock()
	c.setMode(modeDetails)
	if c.queued() != 0 || c.heldCount() != 0 {
		t.Fatal("sent an expired error")
	}
}

func TestTheHeldBufferIsSmall(t *testing.T) {
	f := newFake(t)
	c := starting(t, f)
	notify := func(n int) { Notify(errors.New("error "+strings.Repeat("x ", n)), nil) }
	for i := 0; i <= maxHeld+5; i++ {
		notify(i % (maxHeld + 5)) // the last one repeats the first: counted, not held again
	}
	if c.heldCount() != maxHeld {
		t.Fatalf("held %d", c.heldCount())
	}
	c.setMode(modeDetails)
	waitFor(t, "the held errors", func() bool { return len(f.errorsOf()) == maxHeld })
	report := f.received()[0]
	if report["dropped"].(map[string]any)["errors"] != float64(5) || f.errorsOf()[0]["count"] != float64(2) {
		t.Fatalf("report = %v", report)
	}

	c = starting(t, f)
	for i := 0; i < maxHeld; i++ {
		c.reportError(errors.New(strings.Repeat("y ", 500)+strings.Repeat("z", i+1)), nil,
			&requestView{method: "GET", pattern: "/" + strings.Repeat("r/", 200) + itoa(i)}, "", 0, false)
	}
	c.mu.Lock()
	bytes, size := 0, len(c.held)
	for _, it := range c.held {
		encoded, _ := json.Marshal(it)
		bytes += len(encoded)
	}
	c.mu.Unlock()
	if bytes > maxHeldBytes || size == 0 {
		t.Fatalf("held %d items, %d bytes", size, bytes)
	}
}

func TestTheHeldBufferHasAByteLimit(t *testing.T) {
	f := newFake(t)
	c := starting(t, f)
	for i := 0; i < maxHeld; i++ {
		c.hold(&errItem{Kind: "job", Class: "E", Message: itoa(i) + strings.Repeat("m", 8<<10)})
	}
	if n := c.heldCount(); n == 0 || n >= maxHeld || c.heldBytes > maxHeldBytes {
		t.Fatalf("held %d items, %d bytes", n, c.heldBytes)
	}
}

// A process that reports and exits right after start: Flush asks for the setting itself.
func TestFlushRightAfterStartAsksAndSends(t *testing.T) {
	f := newFake(t)
	starting(t, f)
	Notify(errors.New("fatal at boot"), nil)
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if messages(f) != "fatal at boot" {
		t.Fatalf("messages = %q", messages(f))
	}
}

func TestFlushRightAfterStartSendsNothingWhenOffOrUnknown(t *testing.T) {
	f := newFake(t)
	f.settings = `{"errors":"off"}`
	starting(t, f)
	Notify(errors.New("early"), nil)
	if err := Flush(context.Background()); err != nil || len(f.received()) != 0 {
		t.Fatal("off", err)
	}

	f = newFake(t)
	f.settings = `not json`
	c := starting(t, f)
	Notify(errors.New("early"), nil)
	if err := Flush(context.Background()); err == nil || len(f.received()) != 0 || c.heldCount() != 1 {
		t.Fatal("unknown", err)
	}

	// Nothing held: Flush makes no settings request.
	f = newFake(t)
	starting(t, f)
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.asked) != 0 {
		t.Fatal("asked with nothing to send")
	}
}

func TestReleasedErrorsCountAgainstTheMinuteLimit(t *testing.T) {
	c := &client{perMinute: 3, keys: map[coalesceKey]*errItem{}, kick: make(chan struct{}, 1), holdUntil: time.Now().Add(time.Minute)}
	for i := 0; i < 2; i++ {
		c.hold(&errItem{Class: fmt.Sprintf("Early%d", i)})
	}
	c.release()
	if len(c.queue) != 2 || c.inWin != 2 || c.window == 0 {
		t.Fatalf("queued %d, counted %d in minute %d", len(c.queue), c.inWin, c.window)
	}
}
