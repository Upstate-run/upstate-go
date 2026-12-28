# upstate-go

Errors for Go apps in [Upstate](https://upstate.cloud): every panic and handled error arrives with a stack trace and the request it happened in, grouped by cause, with the request id that links it to the followed request.

It reports errors only. Request traces keep going through OpenTelemetry and the Upstate observer. The package uses the Go standard library alone and needs Go 1.22 or later.

It is the Go counterpart of [`upstate-rails`](https://github.com/Upstate-run/upstate-rails) and [`upstate_phoenix`](https://github.com/Upstate-run/upstate-phoenix) and sends the same error reports.

## Install

```sh
go get github.com/Upstate-run/upstate-go@v0.1.4
```

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /orders/{id}", showOrder)

http.ListenAndServe(":8080", upstate.Middleware(mux))
```

Set `UPSTATE_HEALTH_TOKEN` (the token Upstate shows for the environment) in the app's environment. Without it the package does nothing. With it, errors are reported while **Error reporting** is on for the environment in Upstate. Nothing needs configuring in the app.

## Handled errors

```go
if err := save(order); err != nil {
    upstate.Notify(err, r) // in a handler; with only a context, use upstate.NotifyContext(ctx, err) instead (one call per failure)
    http.Error(w, "could not save", http.StatusInternalServerError)
    return
}
```

`NotifyContext` reports with the request's route and id when the context came from a request served through `Middleware`, and as a background error otherwise.

At shutdown, send what is still queued:

```go
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
_ = upstate.Flush(ctx)
```

## Panics

`Middleware` reports the panic and then panics again with the original value, so net/http (or your own recovery middleware) handles it exactly as it would without Upstate. Put it inside a recovery middleware such as chi's `Recoverer` so it sees the panic first. `http.ErrAbortHandler` is passed on and not reported.

To answer `500 Internal Server Error` instead of re-panicking:

```go
upstate.Configure(upstate.Options{RecoverWith500: true})
```

## Frameworks with their own router

A framework that does not record a net/http pattern, such as Laravel Go, reports from its error handler with `upstate.NotifyRequest` (handled errors) and `upstate.NotifyRecovered` (recovered panics), each taking an `upstate.RequestInfo` with the route template, method and request id.

## What is sent

- The error class (the Go type), the message with secrets masked, up to 40 stack frames (file relative to your module, line, function, and whether it is your code), and the time.
- The route (the `ServeMux` pattern such as `/orders/{id}`; never the concrete path, so it is left out where the router records no pattern), the method, the status of a panic, a coarse user agent class (`browser`, `mobile`, `bot`, `api_client`) and the `X-Request-Id`.
- The app version (the first set of `UPSTATE_REVISION`, `APP_VERSION`, `KAMAL_VERSION`, `REVISION`) and the container hostname.

With every settings check, about every five minutes and even when error reporting is off, the package also sends the process type, the app version and when the process started. Upstate uses them to confirm a deploy. A process sends them once it has run for a minute, if it sets `Options.Role` or has served a request through `Middleware`.

Never request bodies, headers, cookies, query strings, parameter values or local variables. Passwords, tokens, API keys, authorization values, email addresses, card numbers and long random strings are masked in messages. Add words with `Options.FilterKeys`.

## It stays out of the way

Reporting never blocks a request and never raises. Errors are queued, repeated errors are counted instead of queued again, and a background sender delivers them in batches. If Upstate is slow or unreachable the oldest queued errors are dropped.

Just after start the package does not yet know whether error reporting is on. It holds up to 20 errors (64 KB) in memory, with secrets already masked, and sends them when Upstate says it is on. They are thrown away if it says off, or if there is no answer within 30 seconds. A process that exits during that time loses them unless it calls `upstate.Flush`, which asks for the answer and sends what it may. A panic that `Middleware` does not see, such as one during start-up or in your own goroutine, is not reported.

## Settings

| Environment variable | Meaning |
| --- | --- |
| `UPSTATE_HEALTH_TOKEN` | The environment's token. Required. |
| `UPSTATE_URL` | Another Upstate server. Default `https://upstate.cloud`. |
| `UPSTATE_ERRORS` | `1` reports regardless of the Upstate setting, `0` turns the package off. |

`upstate.Configure(upstate.Options{...})` sets the same things in code, plus `Module` and `Root` for marking which frames are your code when the binary is not built with `-trimpath`.

## License

MIT.
