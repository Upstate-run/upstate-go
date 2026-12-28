# 0.1.4

- Each process now tells Upstate its type, your app version and when it started, with the settings check it already makes, so Upstate can confirm a deploy even while a process is idle. Set `Options.Role` to name your workers.
- A process is named to Upstate only once it has run for a minute, so a short command no longer counts as part of your app.

# 0.1.3

- Upstate is told which process is reporting (`Role`, default `web`), so an app without containers counts one component for each process.

# 0.1.2

- Errors from the first seconds after start are no longer lost. A small number are held in memory until Upstate answers whether error reporting is on, then sent, or thrown away if it is off or unknown after 30 seconds. `upstate.Flush` asks for the answer itself when errors are still held.
- `upstate.Flush` now returns an error when Upstate rejects a report while it runs, also when the background sender was the one sending it.

# 0.1.1

- Frameworks that route requests themselves (Laravel Go, for one) can report with their own route and request id: `upstate.NotifyRequest` for handled errors and `upstate.NotifyRecovered` for recovered panics, each taking an `upstate.RequestInfo` (with an optional `Status`, 500 by default). With no request fields set they report a job error. A panic reported after its recovery has returned is sent without a stack trace instead of the reporter's own, so it groups by class and message.

# 0.1.0

- First release: Go apps get Signals errors. `upstate.Middleware` reports panics with a stack trace, `upstate.Notify` and `upstate.NotifyContext` report handled errors, and `upstate.Flush` sends what is queued at shutdown.
- Each error carries the route, method and `X-Request-Id`, so it links to the followed request. Secrets are masked in messages, and no request bodies, headers or query strings are sent.
