package upstate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

type notFoundError struct{ id string }

func (e *notFoundError) Error() string { return "post " + e.id + " not found" }

func TestNotifyWithRequest(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	r := httptest.NewRequest("DELETE", "/posts/7/comments?secret=1", nil)
	r.Header.Set("X-Request-Id", "abc:123")
	r.Header.Set("User-Agent", "curl/8.0")

	Notify(fmt.Errorf("load: %w", &notFoundError{id: "7"}), r)
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	items := f.errorsOf()
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	it := items[0]
	if it["class"] != "*upstate.notFoundError" {
		t.Errorf("class = %v (wrapping must not hide the type)", it["class"])
	}
	if it["message"] != "load: post 7 not found" {
		t.Errorf("message = %v", it["message"])
	}
	ctx := it["context"].(map[string]any)
	if ctx["route"] != nil || ctx["method"] != "DELETE" || ctx["request_id"] != "abc:123" || ctx["user_agent_class"] != "api_client" {
		t.Errorf("context = %v", ctx)
	}
	if _, has := ctx["status"]; has {
		t.Errorf("a handled error has no known status: %v", ctx)
	}
	top := it["frames"].([]any)[0].(map[string]any)
	if top["fn"] == nil || top["path"] != "notify_test.go" {
		t.Errorf("first frame must be the Notify caller: %v", top)
	}
}

func TestNotifyNilRequestIsAJobError(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	Notify(errors.New("queue stalled"), nil)
	_ = Flush(context.Background())
	items := f.errorsOf()
	if len(items) != 1 || items[0]["kind"] != "job" {
		t.Fatalf("items = %v", items)
	}
	if _, has := items[0]["context"]; has {
		t.Errorf("no request, no context: %v", items[0]["context"])
	}
}

func TestNotifyNilErrorIsIgnored(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	Notify(nil, nil)
	NotifyContext(context.Background(), nil)
	if c.queued() != 0 {
		t.Fatal("queued a nil error")
	}
}

func TestNotifyContextInsideAndOutsideMiddleware(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /things/{id}", func(w http.ResponseWriter, r *http.Request) {
		NotifyContext(r.Context(), errors.New("inside"))
	})
	req := httptest.NewRequest("GET", "/things/9", nil)
	req.Header.Set("X-Request-Id", "rid-1")
	serve(Middleware(mux), req)
	NotifyContext(context.Background(), errors.New("outside"))
	_ = Flush(context.Background())

	byMessage := map[string]map[string]any{}
	for _, it := range f.errorsOf() {
		byMessage[it["message"].(string)] = it
	}
	inside := byMessage["inside"]["context"].(map[string]any)
	// The request is copied when Middleware sees it, before the mux records its pattern.
	if _, has := inside["route"]; has || inside["request_id"] != "rid-1" || byMessage["inside"]["kind"] != "request" {
		t.Errorf("inside = %v", byMessage["inside"])
	}
	if byMessage["outside"]["kind"] != "job" {
		t.Errorf("outside = %v", byMessage["outside"])
	}
}

func TestRequestIDFromResponseHeaderAndValidation(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "from-response")
		panic("x")
	}))
	serve(h, httptest.NewRequest("GET", "/a", nil))

	bad := httptest.NewRequest("GET", "/b", nil)
	bad.Header.Set("X-Request-Id", "has spaces and \"quotes\"")
	Notify(errors.New("bad id"), bad)
	_ = Flush(context.Background())

	for _, it := range f.errorsOf() {
		ctx := it["context"].(map[string]any)
		switch it["message"] {
		case "x":
			if ctx["request_id"] != "from-response" {
				t.Errorf("ctx = %v", ctx)
			}
		case "bad id":
			if _, has := ctx["request_id"]; has {
				t.Errorf("an unusable id is dropped, got %v", ctx["request_id"])
			}
		}
	}
}

func TestPathWithoutPatternIsOmitted(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	r := httptest.NewRequest("GET", "/reset/0123456789abcdef0123456789abcdef/done?x=1", nil)
	if got := c.route(viewOf(r)); got != "" {
		t.Errorf("route = %q: the path holds parameter values and must not be sent", got)
	}
}

func TestTypeNameLooksThroughWrappers(t *testing.T) {
	base := &notFoundError{id: "1"}
	if got := typeName(fmt.Errorf("a: %w", fmt.Errorf("b: %w", base))); got != "*upstate.notFoundError" {
		t.Errorf("got %q", got)
	}
	if got := typeName(errors.Join(base, errors.New("x"))); got != "*upstate.notFoundError" {
		t.Errorf("got %q", got)
	}
	if got := typeName(errors.New("plain")); got != "*errors.errorString" {
		t.Errorf("got %q", got)
	}
}

func TestNotifyNeverPanics(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	Notify(panickyError{}, httptest.NewRequest("GET", "/", nil))
	_ = Flush(context.Background())
	items := f.errorsOf()
	if len(items) != 1 || items[0]["message"] != "(message unavailable)" {
		t.Fatalf("items = %v", items)
	}
}

type panickyError struct{}

func (panickyError) Error() string { panic("no") }
