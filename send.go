package upstate

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

const (
	maxWireBytes = 256*1024 - 4096
	maxBackoff   = 600 * time.Second
	pauseAfter   = 10 * time.Minute
)

// batch is one request. A retry resends the same body under the same id.
type batch struct {
	id      string
	errors  []errItem
	dropped int
	epoch   int64
}

func newBatchID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("b%d", time.Now().UnixNano())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func (c *client) payload(b *batch) map[string]any {
	// `process` is what Upstate counts as part of the app, by the same rule as the settings
	// check; null means this process does not count. `role` only attributes the errors.
	var process any
	if name := c.countedProcess(); name != "" {
		process = name
	}
	return map[string]any{
		"process":  process,
		"schema":   1,
		"reporter": map[string]string{"name": "upstate-go", "version": Version},
		"hostname": c.hostname,
		"version":  c.revision,
		"role":     c.role,
		"batch_id": b.id,
		"errors":   b.errors,
		"dropped":  map[string]int{"errors": b.dropped},
	}
}

func (c *client) encode(b *batch) ([]byte, error) {
	body, err := json.Marshal(c.payload(b))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sendLoop sends every flushEvery, or as soon as 50 items are queued.
func (c *client) sendLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.flushEvery)
	defer ticker.Stop()
	expiry := time.NewTimer(c.holdFor)
	defer expiry.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-expiry.C:
			c.expireHeld()
			continue
		case <-ticker.C:
		case <-c.kick:
		}
		if time.Now().UnixNano() < c.notBefore.Load() {
			continue
		}
		for {
			more, err := c.sendOnce(context.Background())
			var lost *lostError
			if (err != nil && !errors.As(err, &lost)) || !more {
				break
			}
		}
	}
}

var errBackoff = errors.New("upstate: reports not sent: Upstate asked to wait before the next request")

// lostError says reports were rejected and dropped for good.
type lostError struct{ msg string }

func (e *lostError) Error() string { return e.msg }

// flush sends everything queued, waiting for a request already in flight first. It honours a
// backoff Upstate asked for: it waits for it when ctx allows, else it returns an error. It
// returns an error when reports were rejected and dropped during the call, by it or by the
// background sender, after sending the rest.
func (c *client) flush(ctx context.Context) error {
	// Rejections from here on are this call's to report, whoever sends: the background
	// sender may hold the batch already, or take it first.
	before, _ := c.lastRejection()
	if err := c.settle(ctx); err != nil {
		return err
	}
	for {
		if wait := time.Until(time.Unix(0, c.notBefore.Load())); wait > 0 && c.hasWork() {
			if deadline, ok := ctx.Deadline(); !ok || time.Now().Add(wait).After(deadline) {
				return errBackoff
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		more, err := c.sendOnce(ctx)
		if errors.Is(err, errBackoff) {
			continue // a backoff began while waiting for the sender: wait it out, or say so
		}
		var l *lostError
		if err != nil && !errors.As(err, &l) {
			return err
		}
		if !more {
			// sendOnce waited for any send in flight, so its result is recorded.
			if after, rejection := c.lastRejection(); after != before {
				return rejection
			}
			return nil
		}
	}
}

func (c *client) lastRejection() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rejections, c.rejection
}

// hasWork says whether anything is queued or held.
func (c *client) hasWork() bool {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
		return c.queued() > 0 || len(c.pending) > 0
	default:
		return true
	}
}

type result struct {
	status     int
	retryAfter time.Duration
	code       string
	err        error
}

// sendOnce sends one batch: a held (failed or split) one first, else a new one. It returns
// whether more may be waiting.
func (c *client) sendOnce(ctx context.Context) (more bool, err error) {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	if !c.enabled() {
		c.pending = nil
		return false, nil
	}
	if time.Now().UnixNano() < c.notBefore.Load() {
		if len(c.pending) > 0 || c.queued() > 0 {
			return false, errBackoff
		}
		return false, nil
	}
	b := c.nextBatch()
	if b == nil {
		return false, nil
	}
	wire, encErr := c.encode(b)
	if encErr != nil {
		return c.queued() > 0, nil // cannot happen with these types; drop the batch
	}
	if len(wire) > maxWireBytes && len(b.errors) > 1 {
		c.pending = append(c.split(b), c.pending...)
		return true, nil
	}
	if b.epoch != c.epoch.Load() {
		return c.queued() > 0 || len(c.pending) > 0, nil // reporting went off: drop it
	}
	res := c.post(ctx, wire)
	if b.epoch != c.epoch.Load() {
		// Reporting went off while the request was in flight: never hold it for a retry.
		return c.queued() > 0 || len(c.pending) > 0, nil
	}
	more, err = c.apply(b, res)
	var l *lostError
	if errors.As(err, &l) {
		c.mu.Lock()
		c.rejections, c.rejection = c.rejections+1, err // before the next sender's turn
		c.mu.Unlock()
	}
	return more, err
}

func (c *client) nextBatch() *batch {
	for len(c.pending) > 0 {
		b := c.pending[0]
		c.pending = c.pending[1:]
		if b.epoch == c.epoch.Load() {
			return b
		} // else reporting went off since: discarded
	}
	return c.take()
}

// split halves a batch; each half gets its own id.
func (c *client) split(b *batch) []*batch {
	mid := len(b.errors) / 2
	return []*batch{
		{id: newBatchID(), errors: b.errors[:mid], dropped: b.dropped, epoch: b.epoch},
		{id: newBatchID(), errors: b.errors[mid:], epoch: b.epoch},
	}
}

func (c *client) post(ctx context.Context, wire []byte) result {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.reportsURL, bytes.NewReader(wire))
	if err != nil {
		return result{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "upstate-go/"+Version)
	resp, err := c.http.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	res := result{status: resp.StatusCode}
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds >= 0 {
		res.retryAfter = min(time.Duration(seconds)*time.Second, maxBackoff)
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		res.code = envelope.Error.Code
	}
	return res
}

// apply acts on an answer. 202 is done. 400, 415 and 422 invalid_report drop the batch.
// 401 and 422 unsupported_schema stop reporting until restart. 403 reporting_disabled drops
// the batch and pauses ten minutes (in auto, capturing stops until the next check). 413
// splits. 429 waits Retry-After. 503 and transport errors retry the same batch with backoff.
func (c *client) apply(b *batch, res result) (bool, error) {
	switch {
	case res.err != nil:
		return false, c.retry(b, 0, c.retryBase, res.err)
	case res.status == http.StatusAccepted:
		c.failures = 0
		return c.queued() > 0 || len(c.pending) > 0, nil
	case res.status == 400 || res.status == 415 || (res.status == 422 && res.code != "unsupported_schema"):
		slog.Warn("upstate: Upstate rejected an error report; batch dropped", "status", res.status)
		c.failures = 0
		return c.queued() > 0 || len(c.pending) > 0, lost(res.status)
	case res.status == 401 || (res.status == 422 && res.code == "unsupported_schema"):
		slog.Warn("upstate: error reporting is stopped until the app restarts", "status", res.status)
		c.stopped.Store(true)
		c.discard()
		c.pending = nil
		return false, lost(res.status)
	case res.status == 403:
		c.failures = 0
		c.notBefore.Store(time.Now().Add(pauseAfter).UnixNano())
		if c.errorsMode == ErrorsAuto {
			c.setMode(modeOff)
			c.pending = nil
		}
		return false, lost(res.status)
	case res.status == 413:
		if len(b.errors) > 1 {
			c.pending = append(c.split(b), c.pending...)
			return true, nil
		}
		return c.queued() > 0 || len(c.pending) > 0, lost(res.status)
	default: // 429, 503 and anything unexpected
		base := c.retryBase
		if res.status == 429 {
			base = 60 * time.Second
		}
		return false, c.retry(b, res.retryAfter, base, fmt.Errorf("upstate answered %d", res.status))
	}
}

// retry holds the batch unchanged and backs off, doubling on consecutive failures up to ten
// minutes. A Retry-After from the server replaces the base wait.
func (c *client) retry(b *batch, retryAfter, base time.Duration, cause error) error {
	if retryAfter > 0 {
		base = retryAfter
	}
	c.failures++
	backoff := min(base<<min(c.failures-1, 10), maxBackoff)
	c.notBefore.Store(time.Now().Add(backoff).UnixNano())
	c.pending = append([]*batch{b}, c.pending...)
	return errors.New("upstate: report not delivered: " + cause.Error())
}

func lost(status int) error {
	return &lostError{msg: fmt.Sprintf("upstate: reports dropped, Upstate answered %d", status)}
}
