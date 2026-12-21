package upstate

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type secretBox struct{ Password, Owner string }

func TestPanicValuesOtherThanErrorsAndStringsSendOnlyTheType(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(secretBox{Password: "hunter2hunter2", Owner: "alice"})
	}))
	serve(h, httptest.NewRequest("GET", "/x", nil))
	_ = Flush(context.Background())
	items := f.errorsOf()
	if len(items) != 1 || items[0]["message"] != "panic: upstate.secretBox" {
		t.Fatalf("items = %v", items)
	}
}

func TestPanicReportsTheCommittedStatus(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		panic("late")
	}))
	serve(h, httptest.NewRequest("GET", "/x", nil))
	_ = Flush(context.Background())
	ctx := f.errorsOf()[0]["context"].(map[string]any)
	if ctx["status"] != float64(202) {
		t.Errorf("status = %v, want the committed 202", ctx["status"])
	}
}

func TestInformationalResponseIsNotAStartedResponse(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.RecoverWith500 = true })
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		panic("early")
	}))
	rec, panicked := serve(h, httptest.NewRequest("GET", "/x", nil))
	if panicked != nil || !strings.Contains(rec.Body.String(), "Internal Server Error") {
		t.Fatalf("panicked=%v body=%q, want a 500 answer", panicked, rec.Body.String())
	}
}

type noFlush struct{ http.ResponseWriter }

func TestFlushErrorsAreNotHidden(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	var got error
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got = http.NewResponseController(w).Flush()
	}))
	h.ServeHTTP(noFlush{httptest.NewRecorder()}, httptest.NewRequest("GET", "/x", nil))
	if got == nil {
		t.Fatal("a writer that cannot flush must make Flush fail")
	}
}

func TestScrubMasksATruncatedQuotedSecret(t *testing.T) {
	out := newScrubber(nil).message(`password="correct horse battery`)
	if strings.Contains(out, "horse") || strings.Contains(out, "battery") {
		t.Errorf("out = %q", out)
	}
}

func TestRoleAndRevisionAreSingleShortLines(t *testing.T) {
	f := newFake(t)
	c := configure(t, f, func(o *Options) {
		o.Role = "job\nrunner" + strings.Repeat("x", 100)
		o.Revision = "v1\n2\t3"
	})
	if len(c.role) > 40 || strings.ContainsAny(c.role, "\r\n\t") || c.role == "" {
		t.Errorf("role = %q", c.role)
	}
	if c.revision != "v123" {
		t.Errorf("revision = %q", c.revision)
	}
	if got := revision("\n\x00"); got != "unknown" {
		t.Errorf("empty revision = %q", got)
	}
	if got := newClient(Options{Role: "\n"}).role; got != "web" {
		t.Errorf("role = %q", got)
	}
}

func TestOffDropsTheRetryBacklog(t *testing.T) {
	f := newFake(t)
	f.status = func(int) int { return http.StatusServiceUnavailable }
	c := configure(t, f, func(o *Options) { o.retryBase = time.Hour })
	Notify(errors.New("held"), nil)
	if err := Flush(context.Background()); err == nil {
		t.Fatal("a 503 is not delivered")
	}
	c.setMode(modeOff)
	c.setMode(modeDetails)
	c.notBefore.Store(0)
	f.status = func(int) int { return http.StatusAccepted }
	_ = Flush(context.Background())
	if n := len(f.received()); n != 1 {
		t.Fatalf("the held batch was sent after off and on again: %d requests", n)
	}
}

func TestFlushWaitsForServerBackoffOrSaysItCannot(t *testing.T) {
	f := newFake(t)
	f.status = func(int) int { return http.StatusServiceUnavailable }
	c := configure(t, f)
	Notify(errors.New("held"), nil)
	_ = Flush(context.Background())
	c.notBefore.Store(time.Now().Add(time.Hour).UnixNano())
	before := len(f.received())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := Flush(ctx); err == nil {
		t.Fatal("Flush must not claim success inside the backoff")
	}
	if len(f.received()) != before {
		t.Fatal("Flush sent inside the server's backoff")
	}
}

func TestFlushSendsLaterBatchesAfterARejectedOne(t *testing.T) {
	f := newFake(t)
	f.status = func(n int) int {
		if n == 1 {
			return http.StatusUnprocessableEntity
		}
		return http.StatusAccepted
	}
	t.Setenv("UPSTATE_HEALTH_TOKEN", "")
	c := newClient(Options{Errors: ErrorsOn, Module: testModule, URL: f.URL}) // no background sender
	c.token = "test-token"
	defaultClient.Store(c)
	t.Cleanup(func() { defaultClient.Store(nil) })
	for i := 0; i < maxBatch+1; i++ {
		Notify(errors.New("e"+strings.Repeat("x", i)), nil)
	}
	if err := Flush(context.Background()); err == nil {
		t.Fatal("rejected reports must be reported")
	}
	if len(f.received()) != 2 || c.queued() != 0 {
		t.Fatalf("requests = %d queued = %d", len(f.received()), c.queued())
	}
}

func TestMiddlewareConstructionStartsTheSettingsCheck(t *testing.T) {
	f := newFake(t)
	old := defaultSettingsFirst
	defaultSettingsFirst = 5 * time.Millisecond
	defer func() { defaultSettingsFirst = old }()
	defaultClient.Store(nil)
	t.Setenv("UPSTATE_HEALTH_TOKEN", "tok")
	t.Setenv("UPSTATE_URL", f.URL)
	t.Setenv("UPSTATE_ERRORS", "")
	t.Cleanup(func() {
		if c := defaultClient.Swap(nil); c != nil {
			c.close()
		}
	})
	_ = Middleware(http.NotFoundHandler()) // no request is served
	waitFor(t, "the settings check", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.asked) > 0
	})
}

func TestNotifyContextFromAnotherGoroutineDoesNotRace(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				NotifyContext(r.Context(), errors.New("bg"))
			}
		}()
		for i := 0; i < 200; i++ {
			w.Header().Set("X-Request-Id", "x")
			w.Header().Set("User-Agent", "u")
			r.Header.Set("X-Request-Id", "y")
		}
		wg.Wait()
	}))
	serve(h, httptest.NewRequest("GET", "/x", nil))
}

func TestCustomHTTPClientNeverFollowsRedirects(t *testing.T) {
	var hits int
	var mu sync.Mutex
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	defer other.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	mine := &http.Client{}
	configure(t, newFake(t), func(o *Options) { o.URL = redirector.URL; o.HTTPClient = mine })
	if mine.CheckRedirect != nil {
		t.Error("the app's own client must not be modified")
	}
	Notify(errors.New("x"), nil)
	_ = Flush(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Fatalf("the redirect was followed %d times", hits)
	}
}

func TestItemCapturedBeforeOptOutIsDropped(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	epoch := c.epoch.Load()
	c.setMode(modeOff)
	c.setMode(modeDetails)
	c.enqueue(&errItem{Kind: "job", Class: "E", Message: "old", At: "2026-12-19T10:00:00Z"}, epoch)
	if c.queued() != 0 {
		t.Fatal("an item captured before the opt-out must not be queued after it")
	}
}

func TestScrubGoSyntaxSecrets(t *testing.T) {
	s := newScrubber(nil)
	for _, in := range []string{
		"Authorization: Basic YTpi", "authorization=Basic dTpw trailing",
		"password=`correct horse battery staple` done", "password=`correct horse",
		`password:map[string]string{"user":"alice smith", "pin":"1 2"} next`,
		`token:[]string{"aa bb", "cc dd"} next`,
	} {
		out := s.message(in)
		for _, leak := range []string{"YTpi", "dTpw", "horse", "staple", "alice", "smith", "aa bb", "cc dd", "1 2"} {
			if strings.Contains(out, leak) {
				t.Errorf("%q -> %q leaks %q", in, out, leak)
			}
		}
	}
	if out := s.message("password=`a b` then ordinary words"); !strings.Contains(out, "ordinary words") {
		t.Errorf("over-masked: %q", out)
	}
}

func TestSendOnceReportsABackoffThatBeganWhileWaiting(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	Notify(errors.New("held"), nil)
	c.notBefore.Store(time.Now().Add(time.Hour).UnixNano())
	if _, err := c.sendOnce(context.Background()); !errors.Is(err, errBackoff) {
		t.Fatalf("err = %v, want the backoff", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := Flush(ctx); err == nil {
		t.Fatal("Flush must not succeed with a queued batch")
	}
	if len(f.received()) != 0 {
		t.Fatal("sent inside the backoff")
	}
}

type fullWriter struct {
	*httptest.ResponseRecorder
}

func (fullWriter) Push(string, *http.PushOptions) error { return nil }

func TestWrapperOffersOnlyWhatTheServerWriterHas(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	check := func(w http.ResponseWriter, wantPush, wantHijack bool) {
		t.Helper()
		var gotPush, gotHijack, gotFlush bool
		h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, gotPush = w.(http.Pusher)
			_, gotHijack = w.(http.Hijacker)
			_, gotFlush = w.(http.Flusher)
		}))
		h.ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
		if gotPush != wantPush || gotHijack != wantHijack || !gotFlush {
			t.Errorf("push=%v hijack=%v flush=%v", gotPush, gotHijack, gotFlush)
		}
	}
	check(fullWriter{httptest.NewRecorder()}, true, false)
	check(httptest.NewRecorder(), false, false)
}

func TestInsecureURLKeepsReportingOff(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://upstate.example": true, "http://localhost:4000": true, "http://127.0.0.1:1": true,
		"http://[::1]:4000": true, "http://upstate.example": false, "ftp://x": false, "": false,
	} {
		if got := insecureURL(url) == ""; got != ok {
			t.Errorf("%q allowed = %v", url, got)
		}
	}
	c := newClient(Options{Token: "tok", URL: "http://upstate.example", Errors: ErrorsOn})
	if c.possible() || c.enabled() {
		t.Fatal("a cleartext remote URL must leave reporting off")
	}
}

func TestOptOutDropsTheInFlightBatch(t *testing.T) {
	var c *client
	f := newFake(t)
	f.status = func(int) int {
		c.setMode(modeOff) // opt-out arrives while the request is in flight
		c.setMode(modeDetails)
		return http.StatusServiceUnavailable
	}
	c = configure(t, f)
	Notify(errors.New("in flight"), nil)
	_ = Flush(context.Background())
	if len(c.pending) != 0 {
		t.Fatal("a batch in flight at opt-out must not be held for a retry")
	}
}

func TestScrubCookiesAndNamedStructs(t *testing.T) {
	s := newScrubber(nil)
	for _, in := range []string{
		"request failed Cookie: a=firstval; b=secondval; c=thirdval",
		"headers: Cookie: sid=abc123xyz; theme=dark-mode",
		`password:main.Creds{User:"alice", Pin:1234} next`,
		`token:&pkg.Conf{Key:"zzz yyy"} next`,
	} {
		out := s.message(in)
		for _, leak := range []string{"secondval", "thirdval", "dark-mode", "alice", "1234", "zzz", "yyy"} {
			if strings.Contains(out, leak) {
				t.Errorf("%q -> %q leaks %q", in, out, leak)
			}
		}
	}
	if out := s.message("x\nafter"); !strings.Contains(out, "after") {
		t.Errorf("%q", out)
	}
}

type emptyReaderFrom struct{ *httptest.ResponseRecorder }

func (emptyReaderFrom) ReadFrom(r io.Reader) (int64, error) { return 0, nil }

func TestReadFromWithNothingWrittenIsNotCommitted(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.RecoverWith500 = true })
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.(io.ReaderFrom).ReadFrom(strings.NewReader(""))
		panic("after empty copy")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(emptyReaderFrom{rec}, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != 500 {
		t.Fatalf("code = %d, want the 500 still sent", rec.Code)
	}
}

type panicOnMethods struct{}

func (panicOnMethods) Error() string  { panic("Error must not run during recovery") }
func (panicOnMethods) Is(error) bool  { panic("Is must not run during recovery") }
func (panicOnMethods) Unwrap() error  { panic("Unwrap must not run during recovery") }
func (panicOnMethods) String() string { panic("String must not run") }

func TestAbortCheckNeverCallsAppErrorMethods(t *testing.T) {
	f := newFake(t)
	configure(t, f)
	h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(panicOnMethods{}) }))
	_, panicked := serve(h, httptest.NewRequest("GET", "/x", nil))
	if _, ok := panicked.(panicOnMethods); !ok {
		t.Fatalf("the original panic must come through, got %v", panicked)
	}
}

type partialReaderFrom struct {
	*httptest.ResponseRecorder
}

func (w partialReaderFrom) ReadFrom(r io.Reader) (int64, error) {
	buf := make([]byte, 4)
	n, _ := r.Read(buf)
	_, _ = w.Write(buf[:n])
	_, _ = r.Read(buf) // the source panics here
	return int64(n), nil
}

type panickyReader struct{ sent bool }

func (p *panickyReader) Read(b []byte) (int, error) {
	if !p.sent {
		p.sent = true
		return copy(b, "data"), nil
	}
	panic("source failed")
}

func TestReadFromPanicAfterBytesCountsAsCommitted(t *testing.T) {
	f := newFake(t)
	configure(t, f, func(o *Options) { o.RecoverWith500 = true })
	var rec *httptest.ResponseRecorder
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.(io.ReaderFrom).ReadFrom(&panickyReader{})
	}))
	rec = httptest.NewRecorder()
	h.ServeHTTP(partialReaderFrom{rec}, httptest.NewRequest("GET", "/x", nil))
	if strings.Contains(rec.Body.String(), "Internal Server Error") {
		t.Fatalf("a 500 body was appended to a started response: %q", rec.Body.String())
	}
	_ = Flush(context.Background())
	ctx := f.errorsOf()[0]["context"].(map[string]any)
	if ctx["status"] != float64(200) {
		t.Errorf("status = %v, want the committed 200", ctx["status"])
	}
}

func TestScrubDigestAndQuotedCookies(t *testing.T) {
	s := newScrubber(nil)
	for _, in := range []string{
		`Authorization: Digest username="bob", realm="r", nonce="n0nce", response="resp0nse"`,
		`Cookie: sid="abc def"; other="second value"; k=v`,
	} {
		out := s.message(in)
		for _, leak := range []string{"bob", "n0nce", "resp0nse", "def", "second", "k=v"} {
			if strings.Contains(out, leak) {
				t.Errorf("%q -> %q leaks %q", in, out, leak)
			}
		}
	}
}

func TestScrubDropsURLQueries(t *testing.T) {
	got := newScrubber(nil).message(`Get "https://api.example.com/v1/users?email=a&code=XYZ#frag": dial tcp: timeout`)
	if strings.Contains(got, "code=XYZ") || strings.Contains(got, "email=a") || !strings.Contains(got, "https://api.example.com/v1/users?") {
		t.Fatalf("URL query reached the message: %q", got)
	}
}

func TestCustomClientCookieJarIsNotUsed(t *testing.T) {
	jar, _ := cookiejar.New(nil)
	c := newClient(Options{HTTPClient: &http.Client{Jar: jar}})
	if c.http.Jar != nil {
		t.Fatal("reports would carry the app's cookies")
	}
}
