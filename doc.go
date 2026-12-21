// Package upstate reports a Go app's errors to Upstate (https://upstate.cloud): panics
// recovered by net/http middleware and errors you hand to Notify, each with a stack trace
// and the request's route, method and request id.
//
// It adds errors only. Request traces keep going through OpenTelemetry and the Upstate
// observer. The package uses the standard library alone.
//
//	mux := http.NewServeMux()
//	mux.HandleFunc("GET /orders/{id}", showOrder)
//	http.ListenAndServe(":8080", upstate.Middleware(mux))
//
// Set UPSTATE_HEALTH_TOKEN. Without it the package does nothing. Reporting then follows the
// environment's Error reporting setting in Upstate.
package upstate
