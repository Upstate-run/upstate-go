//go:build go1.23

package upstate

import "net/http"

// hasPattern says whether this Go version records the matched pattern on the request.
const hasPattern = true

// requestPattern is the ServeMux pattern that matched, e.g. "GET /posts/{id}".
func requestPattern(r *http.Request) string { return r.Pattern }
