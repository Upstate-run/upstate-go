package upstate

import (
	"net/http"
	"runtime"
)

// RequestInfo describes a request served by a framework whose router does not record a
// net/http pattern, for NotifyRequest and NotifyRecovered. Pass what the framework knows;
// every field is optional.
type RequestInfo struct {
	// Method is the HTTP method.
	Method string
	// Route is the route template, such as "/orders/{id}". Never pass the concrete path: it
	// holds the parameter values.
	Route string
	// RequestID is the X-Request-Id of the request.
	RequestID string
	// UserAgent is the raw User-Agent header. Only a coarse class of it is sent.
	UserAgent string
	// Status is the HTTP status of the response, for NotifyRecovered. When zero, 500 is
	// recorded.
	Status int
	// NoStack sends the error without a stack trace, so it is grouped by its class and
	// message. Use it when the error is reported long after the code that raised it ran, so
	// the stack at the call says nothing about the cause.
	NoStack bool
}

// view is nil when info names no request, so the error is reported as a job error.
func (i RequestInfo) view() *requestView {
	if i.Method == "" && i.Route == "" && i.RequestID == "" && i.UserAgent == "" {
		return nil
	}
	return &requestView{method: i.Method, pattern: i.Route, userAgent: i.UserAgent, requestID: i.RequestID}
}

// served marks this process as a web process, as Middleware does, when info names a request.
func (i RequestInfo) served() {
	if i.view() != nil {
		markServed()
	}
}

// NotifyRequest reports a handled error with the request described by info, like Notify does
// for a *http.Request. It returns at once and never panics. A nil error is ignored.
//
// The stack trace is the one of the NotifyRequest call, innermost first, unless
// info.NoStack is set.
func NotifyRequest(err error, info RequestInfo) {
	if err == nil {
		return
	}
	info.served()
	c := current()
	if !c.capturing() {
		return
	}
	var pcs [64]uintptr
	n := 0
	if !info.NoStack {
		n = runtime.Callers(2, pcs[:])
	}
	c.reportError(err, pcs[:n], info.view(), "", 0, false)
}

// NotifyRecovered reports a recovered panic with the request described by info. Call it from
// the deferred function of the framework's recovery, before that function returns, with the
// value recover gave (or the value a framework wrapped it around): the stack trace then
// starts at the code that panicked, and the status is info.Status, or 500 when it is not set. It returns at once, never panics
// and does not recover or panic again. A nil value is ignored. Called after the panic was
// recovered and the deferred function returned, it sends no stack trace, so the error groups
// by its class and message.
func NotifyRecovered(value any, info RequestInfo) {
	if value == nil {
		return
	}
	info.served()
	c := current()
	if !c.capturing() {
		return
	}
	var pcs [64]uintptr
	n := 0
	if !info.NoStack {
		n = runtime.Callers(2, pcs[:])
	}
	status := info.Status
	if status < 100 || status > 599 {
		status = http.StatusInternalServerError
	}
	c.reportError(value, pcs[:n], info.view(), "", status, true)
}
