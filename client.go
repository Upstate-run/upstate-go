package upstate

import (
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultURL = "https://upstate.cloud"

// defaultSettingsFirst is the wait before the first settings check (shortened by tests).
var defaultSettingsFirst = 2 * time.Second

// ErrorsMode is the app's own switch for error reporting.
type ErrorsMode int

const (
	// ErrorsAuto asks Upstate whether Error reporting is on for this environment and reports
	// only while it is. It is the default (unless UPSTATE_ERRORS is set).
	ErrorsAuto ErrorsMode = iota
	// ErrorsOn reports regardless of the setting (the server still accepts reports only
	// while the environment's Error reporting setting is on). Upstate is still asked, which
	// names this process.
	ErrorsOn
	// ErrorsOff never captures, queues or sends, and never asks Upstate.
	ErrorsOff
)

// Options configures the reporter. Everything is optional: with no Configure call the
// reporter reads UPSTATE_HEALTH_TOKEN, UPSTATE_URL and UPSTATE_ERRORS from the environment
// and does nothing without a token.
type Options struct {
	// Token is the environment's health token (default: UPSTATE_HEALTH_TOKEN).
	Token string
	// URL is the Upstate server (default: UPSTATE_URL, else https://upstate.cloud).
	URL string
	// Errors is the app's reporting switch (default: ErrorsAuto, or UPSTATE_ERRORS=1/0).
	Errors ErrorsMode
	// Revision is the app version (default: the first set of UPSTATE_REVISION, APP_VERSION,
	// KAMAL_VERSION, REVISION, else "unknown").
	Revision string
	// Hostname is the container hostname (default: HOSTNAME, /etc/hostname, os.Hostname).
	Hostname string
	// Role is "web" (default) or another process role such as "job".
	Role string
	// Module is the main module path; functions under it are in-app (default: the binary's
	// main module).
	Module string
	// Root is the absolute source directory of the module, for builds without -trimpath
	// whose working directory is not the module root.
	Root string
	// FilterKeys are extra words whose values are masked in messages (like Rails'
	// filter_parameters), on top of the built-in credential words.
	FilterKeys []string
	// RecoverWith500 makes Middleware answer 500 after reporting a panic instead of
	// re-panicking (which leaves recovery to net/http or an outer middleware).
	RecoverWith500 bool
	// HTTPClient sends the reports and the settings checks (default: a client with a 10
	// second timeout). A copy is used that never follows redirects, so the token is not sent
	// to another origin; its CheckRedirect is replaced.
	HTTPClient *http.Client

	// Timing, shortened by tests.
	flushEvery    time.Duration
	settingsFirst time.Duration
	identityAfter time.Duration
	retryBase     time.Duration
	holdFor       time.Duration
}

type settingsMode int32

const (
	modeOff settingsMode = iota
	modeCounts
	modeDetails
)

type client struct {
	token, reportsURL, settingsURL string
	revision, hostname, role       string
	errorsMode                     ErrorsMode
	recover500                     bool
	mod                            moduleInfo
	scrub                          *scrubber
	http                           *http.Client
	flushEvery, retryBase          time.Duration
	settingsFirst                  time.Duration
	identityAfter                  time.Duration
	roleSet                        bool // Options.Role was given

	mode    atomic.Int32 // settingsMode, from Upstate's answer
	known   atomic.Bool  // Upstate has answered (on, off or refused); written under mu
	stopped atomic.Bool  // a 401 or an unsupported schema: silent until restart

	mu        sync.Mutex // guards the queue
	queue     []*errItem
	keys      map[coalesceKey]*errItem
	drops     int
	window    int64 // unix minute of the per-minute cap
	perMinute int
	inWin     int

	// The last send Upstate rejected for good, and how many there were: a Flush reports one
	// that the background sender met while it ran. Guarded by mu.
	rejections int
	rejection  error

	// Errors from before the first answer (ErrorsAuto), guarded by mu. See hold.go.
	held      []*errItem
	heldBytes int
	heldDrops int
	holdFor   time.Duration
	holdUntil time.Time

	kick chan struct{}
	sem  chan struct{} // one request in flight

	pending   []*batch // failed or split batches, resent first
	failures  int
	epoch     atomic.Int64 // bumped when reporting goes off: older held batches are dropped
	notBefore atomic.Int64 // unix nanoseconds: no request before this

	done      chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
}

var defaultClient atomic.Pointer[client]

// Configure replaces the reporter's configuration. Call it once at start-up, before serving
// requests; unsent errors of the previous configuration are discarded. It is optional.
func Configure(opts Options) {
	if old := defaultClient.Swap(newClient(opts)); old != nil {
		old.close()
	}
}

func current() *client {
	if c := defaultClient.Load(); c != nil {
		return c
	}
	fresh := newClient(Options{})
	if defaultClient.CompareAndSwap(nil, fresh) {
		return fresh
	}
	fresh.close()
	return defaultClient.Load()
}

func newClient(o Options) *client {
	c := &client{
		token:         firstNonEmpty(strings.TrimSpace(o.Token), strings.TrimSpace(os.Getenv("UPSTATE_HEALTH_TOKEN"))),
		errorsMode:    o.Errors,
		recover500:    o.RecoverWith500,
		mod:           newModuleInfo(o.Module, o.Root),
		scrub:         newScrubber(o.FilterKeys),
		http:          o.HTTPClient,
		flushEvery:    orDuration(o.flushEvery, 10*time.Second),
		settingsFirst: orDuration(o.settingsFirst, defaultSettingsFirst),
		identityAfter: orDuration(o.identityAfter, identityAfter),
		retryBase:     orDuration(o.retryBase, 10*time.Second),
		holdFor:       orDuration(o.holdFor, defaultHoldFor),
		keys:          map[coalesceKey]*errItem{},
		perMinute:     maxPerMinute,
		kick:          make(chan struct{}, 1),
		sem:           make(chan struct{}, 1),
		done:          make(chan struct{}),
	}
	base := strings.TrimRight(firstNonEmpty(strings.TrimSpace(o.URL), strings.TrimSpace(os.Getenv("UPSTATE_URL")), defaultURL), "/")
	if reason := insecureURL(base); reason != "" {
		slog.Warn("upstate: error reporting is off: " + reason)
		c.token = "" // never send the token in cleartext
	}
	c.reportsURL = base + "/ingest/v1/app-reports"
	c.settingsURL = c.reportsURL + "/settings"
	c.revision = revision(o.Revision)
	c.hostname = hostname(o.Hostname)
	c.role = firstNonEmpty(keepPrintable(strings.TrimSpace(o.Role), 40), "web")
	c.roleSet = strings.TrimSpace(o.Role) != ""
	if c.errorsMode == ErrorsAuto {
		c.errorsMode = envMode(os.Getenv("UPSTATE_ERRORS"))
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: requestTimeout}
	} else {
		cp := *c.http // never mutate the app's client
		cp.Jar = nil  // nor send its cookies with reports
		c.http = &cp
	}
	// Reports carry the health token: never follow a redirect, whatever client is used.
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if c.possible() {
		c.start()
	}
	return c
}

func envMode(value string) ErrorsMode {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true":
		return ErrorsOn
	case "0", "false":
		return ErrorsOff
	}
	return ErrorsAuto
}

// possible reports whether reporting could ever turn on: a token and not switched off.
func (c *client) possible() bool { return c.token != "" && c.errorsMode != ErrorsOff }

// enabled reports whether anything may be captured, queued or sent right now.
func (c *client) enabled() bool {
	if !c.possible() || c.stopped.Load() {
		return false
	}
	if c.errorsMode == ErrorsOn {
		return true
	}
	return settingsMode(c.mode.Load()) != modeOff
}

func (c *client) start() {
	c.holdUntil = time.Now().Add(c.holdFor)
	c.wg.Add(2)
	go c.sendLoop()
	go c.settingsLoop()
}

func (c *client) close() {
	c.closeOnce.Do(func() { close(c.done) })
	c.wg.Wait()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func orDuration(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

// revision is the first set of the revision variables, at most 128 bytes.
func revision(explicit string) string {
	version := strings.TrimSpace(explicit)
	for _, name := range []string{"UPSTATE_REVISION", "APP_VERSION", "KAMAL_VERSION", "REVISION"} {
		if version != "" {
			break
		}
		version = strings.TrimSpace(os.Getenv(name))
	}
	// One line, no control characters (the server rejects a batch otherwise).
	version = strings.TrimSpace(keepPrintable(version, 128))
	if version == "" {
		version = "unknown"
	}
	return version
}

// hostname prefers the full container hostname (Kamal names containers <host>-<12 hex>).
func hostname(explicit string) string {
	name := strings.TrimSpace(explicit)
	if name == "" {
		name = strings.TrimSpace(os.Getenv("HOSTNAME"))
	}
	if name == "" {
		if data, err := os.ReadFile("/etc/hostname"); err == nil {
			name = strings.TrimSpace(string(data))
		}
	}
	if name == "" {
		name, _ = os.Hostname()
	}
	clean := []byte(name)
	for i, b := range clean {
		ok := b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '.' || b == '-'
		if !ok {
			clean[i] = '_'
		}
	}
	name = string(clean)
	if len(name) > 64 {
		name = name[:64]
	}
	if name == "" {
		return "unknown"
	}
	return name
}

// insecureURL says why base cannot be used: the health token and the reports travel in it,
// so it must be https (http only for the local machine).
func insecureURL(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "the Upstate URL is not valid"
	}
	if u.Scheme == "https" {
		return ""
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return ""
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return ""
		}
	}
	return "the Upstate URL must be https (http is only allowed for localhost)"
}
