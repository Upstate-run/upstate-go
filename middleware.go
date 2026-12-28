package upstate

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
)

// Middleware reports panics from the handlers below it, with a stack trace and the request's
// route, method and request id, then re-panics with the original value. net/http (or an outer
// recovery middleware) then handles it exactly as without Middleware, so an app behaves the
// same with reporting on or off. Set Options.RecoverWith500 to answer 500 instead.
//
// http.ErrAbortHandler is not an error and is passed on unreported. Put Middleware inside a
// recovery middleware (such as chi's Recoverer), not outside it, so it sees the panic first.
//
// Middleware adds a request-scoped context so NotifyContext can report with the request's
// data. It does nothing and costs nothing while reporting is off.
func Middleware(next http.Handler) http.Handler {
	current() // start the settings check now, not at the first request
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		markServed()
		c := current()
		if !c.possible() || (!c.recover500 && !c.capturing()) {
			next.ServeHTTP(w, r)
			return
		}
		if _, nested := r.Context().Value(infoKey{}).(*requestInfo); nested {
			next.ServeHTTP(w, r)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), infoKey{}, &requestInfo{view: viewOf(r)}))
		guard, wrapped := guardWriter(w)
		w = wrapped
		defer func() {
			value := recover()
			if value == nil {
				return
			}
			// Compared with == only: an app error type must not run code (Error, Is) here.
			if value == any(http.ErrAbortHandler) {
				panic(value)
			}
			// The panic is on the goroutine serving the request, so the request (with the
			// pattern the mux recorded) and the response headers are safe to read here.
			status := http.StatusInternalServerError
			if guard.wrote && guard.status > 0 {
				status = guard.status
			}
			var pcs [64]uintptr
			n := runtime.Callers(2, pcs[:])
			c.reportError(value, pcs[:n], viewOf(r), guard.ResponseWriter.Header().Get("X-Request-Id"), status, true)
			if !c.recover500 {
				panic(value)
			}
			if !guard.wrote {
				http.Error(guard, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// guardedWriter tells whether a response has started and with which status, and keeps
// http.Flusher, http.Hijacker and http.NewResponseController working.
type guardedWriter struct {
	http.ResponseWriter
	wrote  bool
	status int
}

func (g *guardedWriter) WriteHeader(code int) {
	// An informational response (100 to 199 except 101) is followed by the final one.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		g.ResponseWriter.WriteHeader(code)
		return
	}
	if !g.wrote {
		g.status = code
	}
	g.wrote = true
	g.ResponseWriter.WriteHeader(code)
}

func (g *guardedWriter) Write(p []byte) (int, error) {
	if !g.wrote {
		g.status = http.StatusOK
	}
	g.wrote = true
	return g.ResponseWriter.Write(p)
}

func (g *guardedWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// The optional interfaces of the writer a handler sees match the server's: each is offered
// only when the underlying writer has it. Embedding a helper per interface gives one wrapper
// type per combination.
type flushPart struct{ g *guardedWriter }

// Flush flushes when the underlying writer can; FlushError reports when it cannot, which
// http.NewResponseController.Flush returns to the caller.
func (p flushPart) Flush() { _ = p.FlushError() }

func (p flushPart) FlushError() error {
	g := p.g
	err := http.NewResponseController(g.ResponseWriter).Flush()
	if err == nil && !g.wrote {
		g.wrote, g.status = true, http.StatusOK
	}
	return err
}

type hijackPart struct{ g *guardedWriter }

func (p hijackPart) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	g := p.g
	conn, rw, err := http.NewResponseController(g.ResponseWriter).Hijack()
	if err == nil {
		g.wrote = true
	}
	return conn, rw, err
}

type readFromPart struct{ g *guardedWriter }

func (p readFromPart) ReadFrom(r io.Reader) (int64, error) {
	g := p.g
	cr := &countingReader{r: r}
	// Committed once a byte was read for the writer, also when the source panics partway:
	// the body may already be on the wire. Nothing read means a 500 can still be sent.
	defer func() {
		if cr.n > 0 {
			if !g.wrote {
				g.status = http.StatusOK
			}
			g.wrote = true
		}
	}()
	return g.ResponseWriter.(io.ReaderFrom).ReadFrom(cr)
}

type pushPart struct{ g *guardedWriter }

func (p pushPart) Push(target string, opts *http.PushOptions) error {
	return p.g.ResponseWriter.(http.Pusher).Push(target, opts)
}

// guardWriter wraps w, keeping the optional interfaces w has (and only those).
func guardWriter(w http.ResponseWriter) (*guardedWriter, http.ResponseWriter) {
	g := &guardedWriter{ResponseWriter: w}
	_, f := w.(http.Flusher)
	_, h := w.(http.Hijacker)
	_, r := w.(io.ReaderFrom)
	_, p := w.(http.Pusher)
	switch {
	case !f && !h && !r && !p:
		return g, guardedPlain{g}
	case f && !h && !r && !p:
		return g, guardedF{g, flushPart{g}}
	case !f && h && !r && !p:
		return g, guardedH{g, hijackPart{g}}
	case f && h && !r && !p:
		return g, guardedFH{g, flushPart{g}, hijackPart{g}}
	case !f && !h && r && !p:
		return g, guardedR{g, readFromPart{g}}
	case f && !h && r && !p:
		return g, guardedFR{g, flushPart{g}, readFromPart{g}}
	case !f && h && r && !p:
		return g, guardedHR{g, hijackPart{g}, readFromPart{g}}
	case f && h && r && !p:
		return g, guardedFHR{g, flushPart{g}, hijackPart{g}, readFromPart{g}}
	case !f && !h && !r && p:
		return g, guardedP{g, pushPart{g}}
	case f && !h && !r && p:
		return g, guardedFP{g, flushPart{g}, pushPart{g}}
	case !f && h && !r && p:
		return g, guardedHP{g, hijackPart{g}, pushPart{g}}
	case f && h && !r && p:
		return g, guardedFHP{g, flushPart{g}, hijackPart{g}, pushPart{g}}
	case !f && !h && r && p:
		return g, guardedRP{g, readFromPart{g}, pushPart{g}}
	case f && !h && r && p:
		return g, guardedFRP{g, flushPart{g}, readFromPart{g}, pushPart{g}}
	case !f && h && r && p:
		return g, guardedHRP{g, hijackPart{g}, readFromPart{g}, pushPart{g}}
	case f && h && r && p:
		return g, guardedFHRP{g, flushPart{g}, hijackPart{g}, readFromPart{g}, pushPart{g}}
	}
	return g, g
}

type guardedPlain struct{ *guardedWriter }

type guardedF struct {
	*guardedWriter
	flushPart
}

type guardedH struct {
	*guardedWriter
	hijackPart
}

type guardedFH struct {
	*guardedWriter
	flushPart
	hijackPart
}

type guardedR struct {
	*guardedWriter
	readFromPart
}

type guardedFR struct {
	*guardedWriter
	flushPart
	readFromPart
}

type guardedHR struct {
	*guardedWriter
	hijackPart
	readFromPart
}

type guardedFHR struct {
	*guardedWriter
	flushPart
	hijackPart
	readFromPart
}

type guardedP struct {
	*guardedWriter
	pushPart
}

type guardedFP struct {
	*guardedWriter
	flushPart
	pushPart
}

type guardedHP struct {
	*guardedWriter
	hijackPart
	pushPart
}

type guardedFHP struct {
	*guardedWriter
	flushPart
	hijackPart
	pushPart
}

type guardedRP struct {
	*guardedWriter
	readFromPart
	pushPart
}

type guardedFRP struct {
	*guardedWriter
	flushPart
	readFromPart
	pushPart
}

type guardedHRP struct {
	*guardedWriter
	hijackPart
	readFromPart
	pushPart
}

type guardedFHRP struct {
	*guardedWriter
	flushPart
	hijackPart
	readFromPart
	pushPart
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
