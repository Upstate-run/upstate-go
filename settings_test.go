package upstate

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestClassifySettings(t *testing.T) {
	cases := []struct {
		status  int
		body    string
		mode    settingsMode
		after   time.Duration
		outcome settingsOutcome
	}{
		{200, `{"errors":"details","check_after":300}`, modeDetails, 300 * time.Second, settingsOK},
		{200, `{"errors":"counts","check_after":10}`, modeCounts, 60 * time.Second, settingsOK},
		{200, `{"errors":"off","check_after":99999}`, modeOff, 3600 * time.Second, settingsOK},
		{200, `{"errors":"counts"}`, modeCounts, 300 * time.Second, settingsOK},
		{200, `{"errors":"surprise"}`, modeOff, 0, settingsFailed},
		{200, `not json`, modeOff, 0, settingsFailed},
		{401, ``, modeOff, 0, settingsRejected},
		{403, ``, modeOff, 0, settingsRejected},
		{404, ``, modeOff, 0, settingsRejected},
		{429, ``, modeOff, 0, settingsFailed},
		{503, ``, modeOff, 0, settingsFailed},
	}
	for _, c := range cases {
		mode, after, outcome := classifySettings(c.status, []byte(c.body))
		if mode != c.mode || after != c.after || outcome != c.outcome {
			t.Errorf("%d %s => %v %v %v", c.status, c.body, mode, after, outcome)
		}
	}
}

func TestAutoModeReportsOnlyWhileUpstateSaysOn(t *testing.T) {
	f := newFake(t)
	f.settings = `{"errors":"off","check_after":60}`
	c := configure(t, f, func(o *Options) { o.Errors = ErrorsAuto; o.settingsFirst = 5 * time.Millisecond })

	// Starts off: nothing is queued before the first answer (it is only held), and an off
	// answer throws it away.
	Notify(errors.New("before"), nil)
	if c.queued() != 0 {
		t.Fatal("captured before Upstate said on")
	}
	waitFor(t, "the first settings check", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.asked) > 0
	})
	Notify(errors.New("while off"), nil)
	if c.queued() != 0 {
		t.Fatal("captured while Upstate says off")
	}

	f.mu.Lock()
	f.settings = `{"errors":"details","check_after":60}`
	f.mu.Unlock()
	mode, _, outcome := c.fetchSettings(context.Background())
	if outcome != settingsOK {
		t.Fatal("settings fetch failed")
	}
	c.setMode(mode)
	Notify(errors.New("now on"), nil)
	if c.queued() != 1 {
		t.Fatal("not captured while on")
	}

	c.setMode(modeOff)
	if c.queued() != 0 {
		t.Fatal("going off discards the queue")
	}
}

func TestSettingsLoopAsksWithTheTokenAndAppliesTheAnswer(t *testing.T) {
	f := newFake(t)
	c := configure(t, f, func(o *Options) { o.Errors = ErrorsAuto; o.settingsFirst = 5 * time.Millisecond })
	waitFor(t, "the settings answer", c.enabled)
	f.mu.Lock()
	defer f.mu.Unlock()
	if h := f.asked[0]; h.Get("Authorization") != "Bearer test-token" || h.Get("User-Agent") != "upstate-go/"+Version {
		t.Fatalf("headers = %v", h)
	}
}

func TestForcedOnNeverAsksAndForcedOffNeverReports(t *testing.T) {
	f := newFake(t)
	f.settings = `{"errors":"off"}`
	c := configure(t, f, func(o *Options) { o.Errors = ErrorsOn })
	if !c.enabled() {
		t.Fatal("forced on ignores the setting")
	}
	c = configure(t, f, func(o *Options) { o.Errors = ErrorsOff })
	if c.enabled() || c.possible() {
		t.Fatal("forced off")
	}
}

func TestEnvironmentSwitchAndDefaults(t *testing.T) {
	f := newFake(t)
	t.Setenv("UPSTATE_HEALTH_TOKEN", "from-env")
	t.Setenv("UPSTATE_URL", f.URL+"/")
	t.Setenv("UPSTATE_ERRORS", "1")
	for _, name := range []string{"UPSTATE_REVISION", "APP_VERSION", "KAMAL_VERSION", "REVISION"} {
		t.Setenv(name, "")
	}
	t.Setenv("KAMAL_VERSION", "kamal-sha")
	t.Setenv("REVISION", "later")
	Configure(Options{})
	t.Cleanup(func() { defaultClient.Swap(nil).close() })
	c := current()
	if c.token != "from-env" || c.reportsURL != f.URL+"/ingest/v1/app-reports" || c.errorsMode != ErrorsOn || c.revision != "kamal-sha" || c.role != "web" {
		t.Fatalf("client = %+v", c)
	}
	t.Setenv("UPSTATE_ERRORS", "false")
	if newClient(Options{}).errorsMode != ErrorsOff {
		t.Fatal("UPSTATE_ERRORS=false")
	}
	t.Setenv("UPSTATE_ERRORS", "")
	t.Setenv("UPSTATE_URL", "")
	if cl := newClient(Options{}); cl.errorsMode != ErrorsAuto || cl.reportsURL != "https://upstate.cloud/ingest/v1/app-reports" {
		t.Fatalf("defaults: %v %s", cl.errorsMode, cl.reportsURL)
	}
	t.Setenv("KAMAL_VERSION", "")
	t.Setenv("REVISION", "")
	if revision("") != "unknown" {
		t.Fatal("revision default")
	}
}

func TestForcedOnAsksSettingsAndIgnoresTheAnswer(t *testing.T) {
	f := newFake(t)
	f.settings = `{"errors":"off","check_after":60}`
	c := configure(t, f, func(o *Options) {
		o.Role = "worker"
		o.settingsFirst, o.identityAfter = 100*time.Millisecond, time.Nanosecond
	})
	Notify(errors.New("queued before the answer"), nil)
	waitFor(t, "the first settings check", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.asked) > 0
	})
	c.close() // joins the settings loop, so the answer has been dealt with
	f.mu.Lock()
	query := f.queries[0]
	f.mu.Unlock()
	if query != "process=worker" {
		t.Fatalf("query = %q", query)
	}
	if kept := c.queued() + len(f.errorsOf()); kept != 1 {
		t.Fatalf("an off answer in forced-on mode kept %d of 1 queued errors", kept)
	}
	if !c.enabled() || !c.capturing() {
		t.Fatal("forced on stays on whatever the answer says")
	}
}
