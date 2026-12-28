package upstate

import (
	"context"
	"strings"
	"testing"
)

func TestNotifyRequestAndRecovered(t *testing.T) {
	f := newFake(t)
	configure(t, f)

	NotifyRequest(nil, RequestInfo{})
	NotifyRecovered(nil, RequestInfo{})
	NotifyRequest(errString("charge failed for order 42"), RequestInfo{Method: "get", Route: "/orders/{id}", RequestID: "req-1", UserAgent: "curl/8"})
	NotifyRequest(errString("late failure for order 7"), RequestInfo{Method: "GET", Route: "/orders/{id}", NoStack: true})
	func() {
		defer func() {
			NotifyRecovered(recover(), RequestInfo{Method: "POST", Route: "/boom/{id}", RequestID: "req-2"})
		}()
		explode(nil)
	}()
	func() {
		defer func() {
			NotifyRecovered(recover(), RequestInfo{Method: "GET", Route: "/stream/{id}", Status: 200})
		}()
		explode(nil)
	}()
	func() {
		defer func() {
			NotifyRecovered(recover(), RequestInfo{NoStack: true})
		}()
		panic(struct{ secret string }{"hunter2"})
	}()
	NotifyRecovered("late panic in order 9", RequestInfo{Method: "GET", Route: "/late/{id}"})
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	items := f.errorsOf()
	if len(items) != 6 {
		t.Fatalf("want 6 items, got %d: %v", len(items), items)
	}
	handled, late, panicked := items[0], items[1], items[2]
	ctx := handled["context"].(map[string]any)
	if ctx["route"] != "/orders/{id}" || ctx["method"] != "GET" || ctx["request_id"] != "req-1" || ctx["user_agent_class"] != "api_client" {
		t.Fatalf("handled context: %v", ctx)
	}
	if handled["kind"] != "request" || len(handled["frames"].([]any)) == 0 {
		t.Fatalf("handled item: %v", handled)
	}
	if frames, _ := late["frames"].([]any); len(frames) != 0 {
		t.Fatalf("NoStack must send no frames: %v", frames)
	}
	if panicked["class"] != "runtime.Error" {
		t.Fatalf("panic class: %v", panicked["class"])
	}
	pctx := panicked["context"].(map[string]any)
	if pctx["route"] != "/boom/{id}" || pctx["request_id"] != "req-2" || pctx["status"] != float64(500) {
		t.Fatalf("panic context: %v", pctx)
	}
	if frames, _ := items[5]["frames"].([]any); len(frames) != 0 {
		t.Fatalf("a panic reported outside its recovery must send no frames: %v", frames)
	}
	if c := items[3]["context"].(map[string]any); c["status"] != float64(200) {
		t.Fatalf("Status must be recorded: %v", c)
	}
	job := items[4]
	jobFrames, _ := job["frames"].([]any)
	if job["kind"] != "job" || job["context"] != nil || job["message"] != "panic: struct { secret string }" || len(jobFrames) != 0 {
		t.Fatalf("a panic without a request must be a stackless job error that shows only the type: %v", job)
	}
	top := panicked["frames"].([]any)[0].(map[string]any)
	if !strings.HasSuffix(top["fn"].(string), "explode") || top["in_app"] != true {
		t.Fatalf("the panic stack must start at the code that panicked: %v", top)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// An app that reports through the hooks, without Middleware, is a web process once a hook
// names a request; one that only reports jobs or commands is not.
func TestAHookThatNamesARequestMakesAWebProcess(t *testing.T) {
	served := servedRequest.Load()
	t.Cleanup(func() { servedRequest.Store(served) })
	configure(t, newFake(t))

	for name, hook := range map[string]func(RequestInfo){
		"NotifyRequest":   func(i RequestInfo) { NotifyRequest(errString("failed"), i) },
		"NotifyRecovered": func(i RequestInfo) { NotifyRecovered("failed", i) },
	} {
		servedRequest.Store(false)
		hook(RequestInfo{NoStack: true})
		if servedRequest.Load() {
			t.Errorf("%s without a request marked a web process", name)
		}
		hook(RequestInfo{Method: "GET", Route: "/orders/{id}"})
		if !servedRequest.Load() {
			t.Errorf("%s with a request did not mark a web process", name)
		}
	}
}
