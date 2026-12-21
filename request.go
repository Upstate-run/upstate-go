package upstate

import (
	"net/http"
	"regexp"
	"strings"
)

var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:\-]{1,128}$`)

// requestView is the part of a request that is reported, copied once so another goroutine
// never reads a request (or headers) the handler is still writing.
type requestView struct {
	method, pattern, userAgent, requestID string
}

func viewOf(r *http.Request) *requestView {
	if r == nil {
		return nil
	}
	v := &requestView{method: r.Method, pattern: requestPattern(r), userAgent: r.Header.Get("User-Agent"), requestID: r.Header.Get("X-Request-Id")}
	return v
}

// requestInfo is what Middleware keeps of the request in its context, so NotifyContext can
// report with the same method and request id. It is a copy taken when the request arrived.
type requestInfo struct {
	view *requestView
}

type infoKey struct{}

// requestContext builds the allowlisted context: route (the route template when the router
// recorded one), method, status (known for panics), user_agent_class and request_id. Never
// bodies, headers, cookies, query strings, path parameter values or an unmatched path.
// respID is the response's X-Request-Id, read only by the goroutine serving the request.
func (c *client) requestContext(v *requestView, respID string, status int) map[string]any {
	if v == nil {
		return nil
	}
	ctx := map[string]any{}
	if route := c.route(v); route != "" {
		ctx["route"] = route
	}
	if v.method != "" {
		ctx["method"] = strings.ToUpper(keepPrintable(v.method, 16))
	}
	if status > 0 {
		ctx["status"] = status
	}
	ctx["user_agent_class"] = userAgentClass(v.userAgent)
	if id := firstValidID(v.requestID, respID); id != "" {
		ctx["request_id"] = id
	}
	return ctx
}

// route is the ServeMux pattern without its method and host ("/posts/{id}"). Without a
// pattern there is no trusted template (the path holds the parameter values), so it is empty.
func (c *client) route(v *requestView) string {
	pattern := v.pattern
	if first, rest, ok := strings.Cut(pattern, " "); ok && first != "" && first == strings.ToUpper(first) {
		pattern = strings.TrimSpace(rest)
	}
	if pattern != "" && !strings.HasPrefix(pattern, "/") {
		if i := strings.Index(pattern, "/"); i >= 0 {
			pattern = pattern[i:] // drop the host
		}
	}
	if pattern == "" {
		return ""
	}
	// Each segment on its own: a path is one long run of word characters and slashes.
	segments := strings.Split(pattern, "/")
	for i, segment := range segments {
		segments[i] = c.scrub.message(segment)
	}
	return cut(strings.Join(segments, "/"), maxPathBytes)
}

// firstValidID is the first usable request id of the request, then of the response.
func firstValidID(ids ...string) string {
	for _, id := range ids {
		if requestIDRe.MatchString(id) {
			return id
		}
	}
	return ""
}

var (
	botRe    = regexp.MustCompile(`bot|crawler|spider|slurp|facebookexternalhit|preview`)
	mobileRe = regexp.MustCompile(`iphone|ipad|android|mobile`)
	browseRe = regexp.MustCompile(`mozilla|chrome|safari|firefox|edge|opera`)
	apiRe    = regexp.MustCompile(`curl|wget|httpie|postman|python|ruby|go-http|java|okhttp|axios|node|hackney|req/|finch|mint`)
)

// userAgentClass is a coarse class of the user agent. The raw string is never sent.
func userAgentClass(agent string) string {
	if agent == "" {
		return "none"
	}
	agent = strings.ToLower(agent)
	switch {
	case botRe.MatchString(agent):
		return "bot"
	case mobileRe.MatchString(agent):
		return "mobile"
	case browseRe.MatchString(agent):
		return "browser"
	case apiRe.MatchString(agent):
		return "api_client"
	}
	return "other"
}
