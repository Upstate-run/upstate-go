//go:build !go1.23

package upstate

import "net/http"

// hasPattern says whether this Go version records the matched pattern on the request.
const hasPattern = false

// requestPattern is empty before Go 1.23, which does not record the matched pattern. The
// request path is reported instead.
func requestPattern(*http.Request) string { return "" }
