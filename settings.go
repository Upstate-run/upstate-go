package upstate

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"time"
)

const (
	defaultCheckAfter = 300
	minCheckAfter     = 60
	maxCheckAfter     = 3600
	settingsRetry     = 60 * time.Second
	rejectedWait      = 15 * time.Minute
	requestTimeout    = 10 * time.Second
)

// settingsLoop asks Upstate whether Error reporting is on for this environment. It starts as
// off, asks shortly after start (never blocking a request), then every check_after seconds
// plus or minus 10%. A failed check keeps the last answer and retries after 60 seconds,
// doubling up to check_after; 401, 403 and 404 leave it off and ask again after 15 minutes.
// With ErrorsOn it asks too, to name the process, and the answer changes nothing.
func (c *client) settingsLoop() {
	defer c.wg.Done()
	wait := c.settingsFirst
	failures := 0
	// When a process too young to name itself checks again. Fixed before the first request
	// and kept until a check starts with the process old enough.
	var earlyAt time.Time
	if again := c.earlyCheck(); again > 0 {
		earlyAt = time.Now().Add(again)
	}
	checkAfter := time.Duration(defaultCheckAfter) * time.Second
	for {
		select {
		case <-c.done:
			return
		case <-time.After(wait):
		}
		if time.Since(processStart) >= c.identityAfter {
			earlyAt = time.Time{} // this check can name the process
		}
		mode, after, outcome := c.fetchSettings(context.Background())
		apply := c.setMode
		if c.errorsMode != ErrorsAuto {
			apply = func(settingsMode) {} // forced on: the answer changes nothing
		}
		switch outcome {
		case settingsOK:
			failures = 0
			checkAfter = after
			apply(mode)
			wait = jitter(checkAfter)
			if !earlyAt.IsZero() {
				wait = min(wait, max(time.Until(earlyAt), 0))
			}
		case settingsRejected:
			failures = 0
			apply(modeOff)
			wait = rejectedWait
		default:
			failures++
			wait = min(settingsRetry<<min(failures-1, 10), checkAfter)
		}
	}
}

type settingsOutcome int

const (
	settingsOK settingsOutcome = iota
	settingsRejected
	settingsFailed
)

func (c *client) fetchSettings(ctx context.Context) (settingsMode, time.Duration, settingsOutcome) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	target := c.settingsURL
	if process := c.countedProcess(); process != "" {
		target += "?process=" + url.QueryEscape(process)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return modeOff, 0, settingsFailed
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "upstate-go/"+Version)
	c.nameRun(req.Header)
	resp, err := c.http.Do(req)
	if err != nil {
		return modeOff, 0, settingsFailed
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifySettings(resp.StatusCode, body)
}

// classifySettings turns an answer into a mode and the wait until the next check.
func classifySettings(status int, body []byte) (settingsMode, time.Duration, settingsOutcome) {
	switch {
	case status == http.StatusOK:
		var answer struct {
			Errors     string `json:"errors"`
			CheckAfter int    `json:"check_after"`
		}
		if json.Unmarshal(body, &answer) != nil {
			return modeOff, 0, settingsFailed
		}
		after := time.Duration(defaultCheckAfter) * time.Second
		if answer.CheckAfter > 0 {
			after = time.Duration(min(max(answer.CheckAfter, minCheckAfter), maxCheckAfter)) * time.Second
		}
		switch answer.Errors {
		case "off":
			return modeOff, after, settingsOK
		case "counts":
			return modeCounts, after, settingsOK
		case "details":
			return modeDetails, after, settingsOK
		}
		return modeOff, 0, settingsFailed
	case status == 401 || status == 403 || status == 404:
		return modeOff, 0, settingsRejected
	}
	return modeOff, 0, settingsFailed
}

// setMode records Upstate's answer. Going off discards what was queued or held; on releases
// what was held since start.
func (c *client) setMode(mode settingsMode) {
	c.mode.Store(int32(mode))
	if mode == modeOff {
		c.known.Store(true)
		c.epoch.Add(1) // held (retry) batches of before are dropped, even if sent later
		c.discard()
		return
	}
	c.release()
}

func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.9 + 0.2*rand.Float64()))
}
