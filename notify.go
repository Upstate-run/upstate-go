package upstate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"time"
)

// Notify reports a handled error, with the request's route, method and request id (the
// X-Request-Id header) when r is not nil. It returns at once: the report is queued and sent
// in the background. A nil error is ignored. It never panics.
//
// The stack trace is the one of the Notify call, innermost first.
func Notify(err error, r *http.Request) {
	if err == nil {
		return
	}
	c := current()
	if !c.capturing() {
		return
	}
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	c.reportError(err, pcs[:n], viewOf(r), "", 0, false)
}

// NotifyContext reports a handled error from code that has only a context. Inside a request
// served through Middleware, the context carries the request, so the report has the same
// route, method and request id as Notify(err, r). Elsewhere (a background goroutine) it is
// reported as a job error without request data.
func NotifyContext(ctx context.Context, err error) {
	if err == nil {
		return
	}
	c := current()
	if !c.capturing() {
		return
	}
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	if ctx != nil {
		if info, ok := ctx.Value(infoKey{}).(*requestInfo); ok {
			c.reportError(err, pcs[:n], info.view, "", 0, false)
			return
		}
	}
	c.reportError(err, pcs[:n], nil, "", 0, false)
}

// Flush sends what is queued and waits for it, up to ctx's deadline. Call it when the
// process shuts down. It returns an error when the reports could not be delivered. Just after
// start, when errors are still held because Upstate has not said whether error reporting is
// on, it asks first.
func Flush(ctx context.Context) error {
	return current().flush(ctx)
}

// reportError queues a handled error or a recovered panic. It never raises.
func (c *client) reportError(value any, pcs []uintptr, v *requestView, respID string, status int, panicked bool) {
	defer func() { _ = recover() }()
	epoch := c.epoch.Load() // an opt-out while the item is built makes enqueue drop it
	if !c.capturing() {
		return
	}
	class, message := describe(value, panicked)
	kind := "job"
	if v != nil {
		kind = "request"
	}
	it := &errItem{
		Kind:    kind,
		Class:   keepPrintable(c.scrub.message(class), maxClassBytes),
		Message: c.scrub.message(message),
		At:      time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		Frames:  c.mod.frames(pcs, panicked),
		Context: c.requestContext(v, respID, status),
	}
	if it.Class == "" {
		it.Class = "Error"
	}
	c.enqueue(it, epoch)
}

// describe gives the class and message of an error or a panic value. The class is the Go
// type, looking through fmt.Errorf wrappers (every wrapped error would otherwise be a
// *fmt.wrapError); a runtime error is "runtime.Error"; a panic of any other value is "panic".
func describe(value any, panicked bool) (class, message string) {
	defer func() {
		if recover() != nil {
			message = "(message unavailable)"
		}
	}()
	err, isErr := value.(error)
	if !isErr {
		if panicked {
			// Only a string is shown: any other value may hold private fields that fmt
			// prints without their names, which no key-based filter can recognize.
			if text, ok := value.(string); ok {
				return "panic", text
			}
			return "panic", "panic: " + fmt.Sprintf("%T", value)
		}
		return reflect.TypeOf(value).String(), fmt.Sprint(value)
	}
	message = err.Error()
	if _, ok := err.(runtime.Error); ok {
		return "runtime.Error", message
	}
	return typeName(err), message
}

func typeName(err error) string {
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("%T", err)
		switch name {
		case "*fmt.wrapError":
			err = errors.Unwrap(err)
		case "*fmt.wrapErrors", "*errors.joinError":
			multi, ok := err.(interface{ Unwrap() []error })
			if !ok || len(multi.Unwrap()) == 0 {
				return name
			}
			err = multi.Unwrap()[0]
		default:
			return strings.TrimSpace(name)
		}
		if err == nil {
			return "error"
		}
	}
	return "error"
}
