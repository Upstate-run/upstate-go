# 0.1.0

- First release: Go apps get Signals errors. `upstate.Middleware` reports panics with a stack trace, `upstate.Notify` and `upstate.NotifyContext` report handled errors, and `upstate.Flush` sends what is queued at shutdown.
- Each error carries the route, method and `X-Request-Id`, so it links to the followed request. Secrets are masked in messages, and no request bodies, headers or query strings are sent.
