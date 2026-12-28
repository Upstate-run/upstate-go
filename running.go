package upstate

import (
	"math/rand/v2"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"
)

// Upstate confirms a deploy from what each process says on its settings check: its type, the
// version it runs and when it started. A process says so only once it has run for a minute,
// so a command that runs and exits is not counted.

const identityAfter = time.Minute

var (
	processStart = time.Now()
	// Whether this process has served a request, which is what makes it a web process when
	// no Role is configured.
	servedRequest atomic.Bool

	processName = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,40}$`)
	versionName = regexp.MustCompile(`^[A-Za-z0-9_.\-+:/@]{1,128}$`)
)

func markServed() {
	if !servedRequest.Load() {
		servedRequest.Store(true)
	}
}

// declaredProcess is the configured Role, else "web" once a request has been served. A
// command of the same program that serves nothing and has no Role names no process.
func (c *client) declaredProcess() string {
	switch {
	case c.roleSet:
		return c.role
	case servedRequest.Load():
		return "web"
	}
	return ""
}

// countedProcess is the process type to name to Upstate, which then counts it as part of the
// app: the one rule for both the query and the headers. It is empty for a process under a
// minute old, so a command that runs and exits is not counted, whatever its Role.
func (c *client) countedProcess() string {
	process := c.declaredProcess()
	if time.Since(processStart) < c.identityAfter || !processName.MatchString(process) {
		return ""
	}
	return process
}

// nameRun adds the three headers to a settings check. A value the server would not take is
// not sent, and neither are the other two.
func (c *client) nameRun(header http.Header) {
	process := c.countedProcess()
	if process == "" || !versionName.MatchString(c.revision) || c.revision == "unknown" {
		return
	}
	header.Set("Upstate-Process", process)
	header.Set("Upstate-Version", c.revision)
	header.Set("Upstate-Booted-At", processStart.UTC().Format(time.RFC3339))
}

// earlyCheck is how long until the second check, for a process too young to name itself on
// the first: 75 to 105 seconds after start, so a restarted fleet does not ask at once. Zero
// once the process is old enough for an ordinary check to do.
func (c *client) earlyCheck() time.Duration {
	age := time.Since(processStart)
	if age >= c.identityAfter {
		return 0
	}
	due := c.identityAfter + c.identityAfter/4 + time.Duration(rand.Int64N(int64(c.identityAfter/2)+1))
	return due - age
}
