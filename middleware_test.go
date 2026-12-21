package upstate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(h http.Handler, req *http.Request) (rec *httptest.ResponseRecorder, panicked any) {
	rec = httptest.NewRecorder()
	func() {
		defer func() { panicked = recover() }()
		h.ServeHTTP(rec, req)
	}()
	return rec, panicked
}

func explode(map[string]int) { var m map[string]int; m["a"] = 1 }

func TestMiddlewareReportsPanicAndRepanics(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /posts/{id}", func(http.ResponseWriter, *http.Request) { explode(nil) })
	req := httptest.NewRequest("GET", "/posts/42?token=secret&q=1", nil)
	req.Header.Set("X-Request-Id", "req-123")
	req.Header.Set("User-Agent", "Mozilla/5.0 Chrome")

	_, panicked := serve(Middleware(mux), req)
	if panicked == nil {
		t.Fatal("the panic must continue, as without Middleware")
	}
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	items := f.errorsOf()
	if len(items) != 1 {
		t.Fatalf("want 1 error, got %d", len(items))
	}
	it := items[0]
	if it["kind"] != "request" || it["class"] != "runtime.Error" {
		t.Errorf("kind/class = %v/%v", it["kind"], it["class"])
	}
	if !strings.Contains(it["message"].(string), "assignment to entry in nil map") {
		t.Errorf("message = %v", it["message"])
	}
	ctx := it["context"].(map[string]any)
	if ctx["method"] != "GET" || ctx["status"] != float64(500) || ctx["request_id"] != "req-123" || ctx["user_agent_class"] != "browser" {
		t.Errorf("context = %v", ctx)
	}
	// Before Go 1.23 there is no matched pattern, so no route (never the concrete path).
	route, hasRoute := ctx["route"].(string)
	if hasPattern && route != "/posts/{id}" || !hasPattern && hasRoute {
		t.Errorf("route = %q (%v)", route, hasRoute)
	}
	for _, v := range ctx {
		if s, ok := v.(string); ok && (strings.Contains(s, "secret") || strings.Contains(s, "q=1")) {
			t.Errorf("query string leaked into context: %v", ctx)
		}
	}
	frames := it["frames"].([]any)
	first := frames[0].(map[string]any)
	if first["fn"] != "upstate-go.explode" && !strings.HasSuffix(first["fn"].(string), "explode") {
		t.Errorf("first frame = %v, want the panicking function", first)
	}
	if first["in_app"] != true || first["path"] != "middleware_test.go" || first["line"].(float64) < 1 {
		t.Errorf("first frame = %v", first)
	}
	for _, raw := range frames {
		fr := raw.(map[string]any)
		if strings.HasPrefix(fr["fn"].(string), "runtime.gopanic") || strings.HasPrefix(fr["fn"].(string), "runtime.panic") {
			t.Errorf("runtime panic frames must be dropped: %v", fr)
		}
	}
	var sawStd bool
	for _, raw := range frames {
		if raw.(map[string]any)["path"] == "gem:std" {
			sawStd = true
		}
	}
	if !sawStd {
		t.Error("net/http frames should collapse to gem:std")
	}
}

func TestMiddlewareRecoverWith500(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.RecoverWith500 = true })
	h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec, panicked := serve(h, httptest.NewRequest("POST", "/x", nil))
	if panicked != nil {
		t.Fatalf("must not re-panic, got %v", panicked)
	}
	if rec.Code != 500 {
		t.Errorf("status = %d", rec.Code)
	}
	_ = Flush(context.Background())
	items := f.errorsOf()
	if len(items) != 1 || items[0]["class"] != "panic" || items[0]["message"] != "boom" {
		t.Fatalf("items = %v", items)
	}
}

func TestMiddlewareRecoverWith500KeepsStartedResponse(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.RecoverWith500 = true })
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		panic("late")
	}))
	rec, panicked := serve(h, httptest.NewRequest("GET", "/x", nil))
	if panicked != nil || rec.Code != http.StatusAccepted {
		t.Fatalf("panicked=%v code=%d", panicked, rec.Code)
	}
}

func TestMiddlewareAbortHandlerIsNotReported(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	_, panicked := serve(h, httptest.NewRequest("GET", "/x", nil))
	if panicked != http.ErrAbortHandler {
		t.Fatalf("panicked = %v", panicked)
	}
	_ = Flush(context.Background())
	if n := len(f.errorsOf()); n != 0 {
		t.Fatalf("reported %d", n)
	}
}

func TestMiddlewareIsTransparentWhenOff(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.Errors = ErrorsOff })
	called := false
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.Context().Value(infoKey{}) != nil {
			t.Error("no request context is added while off")
		}
	}))
	serve(h, httptest.NewRequest("GET", "/x", nil))
	if !called {
		t.Fatal("handler not called")
	}
}

func TestMiddlewareKeepsFlusher(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.RecoverWith500 = true })
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
	}))
	serve(h, httptest.NewRequest("GET", "/x", nil))
}

func TestNestedMiddlewareReportsOnce(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	h := Middleware(Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("twice") })))
	serve(h, httptest.NewRequest("GET", "/x", nil))
	_ = Flush(context.Background())
	if n := len(f.errorsOf()); n != 1 {
		t.Fatalf("reported %d, want 1", n)
	}
}
