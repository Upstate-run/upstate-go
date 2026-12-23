package upstate

import "time"

const (
	maxQueue     = 500     // unsent items; the oldest are dropped and counted
	maxBatch     = 100     // errors per request
	flushAt      = 50      // queued items that start a send before the interval
	maxPerMinute = 200     // new (not repeated) errors per minute per process
	maxCount     = 1000000 // the server's limit for count
)

// errItem is one error of the wire format.
type errItem struct {
	Kind    string         `json:"kind"`
	Class   string         `json:"class"`
	Message string         `json:"message"`
	At      string         `json:"at"`
	Count   int            `json:"count,omitempty"`
	Frames  []frame        `json:"frames,omitempty"`
	Context map[string]any `json:"context,omitempty"`
}

// coalesceKey identifies identical errors: the same kind, class, scrubbed message, route,
// hour and top in-app frames.
type coalesceKey struct {
	kind, class, message, hour, route, frames string
}

func keyOf(it *errItem) coalesceKey {
	frames := it.Frames
	var top []frame
	for _, f := range frames {
		if f.InApp {
			top = append(top, f)
		}
	}
	if len(top) == 0 {
		top = frames
	}
	var sig string
	for i, f := range top {
		if i == 3 {
			break
		}
		sig += f.Path + "|" + f.Fn + "|" + itoa(f.Line) + ";"
	}
	route, _ := it.Context["route"].(string)
	hour := it.At
	if len(hour) > 13 {
		hour = hour[:13]
	}
	return coalesceKey{it.Kind, it.Class, it.Message, hour, route, sig}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for ; n > 0; n /= 10 {
		i--
		b[i] = byte('0' + n%10)
	}
	return string(b[i:])
}

// enqueue adds an item without ever blocking. A repeat of an error still waiting only grows
// its count. Past 200 new errors a minute a new error is dropped (and counted in
// dropped.errors); past 500 queued items the oldest is dropped.
func (c *client) enqueue(it *errItem, epoch int64) {
	c.mu.Lock()
	if c.epoch.Load() != epoch {
		c.mu.Unlock()
		return // reporting went off while this was captured
	}
	if c.errorsMode == ErrorsAuto && !c.known.Load() {
		c.holdLocked(it) // nothing is sent until Upstate says on
		c.mu.Unlock()
		return
	}
	key := keyOf(it)
	if waiting, ok := c.keys[key]; ok {
		waiting.Count = min(waiting.Count+1, maxCount)
		c.mu.Unlock()
		return
	}
	minute := time.Now().Unix() / 60
	if minute != c.window {
		c.window, c.inWin = minute, 0
	}
	if c.inWin >= c.perMinute {
		c.drops++
		c.mu.Unlock()
		return
	}
	c.inWin++
	it.Count = 1
	if len(c.queue) >= maxQueue {
		oldest := c.queue[0]
		c.queue = c.queue[1:]
		delete(c.keys, keyOf(oldest))
		c.drops += oldest.Count
	}
	c.queue = append(c.queue, it)
	c.keys[key] = it
	full := len(c.queue) >= flushAt
	c.mu.Unlock()
	if full {
		select {
		case c.kick <- struct{}{}:
		default:
		}
	}
}

// discard drops everything queued or held (reporting went off).
func (c *client) discard() {
	c.mu.Lock()
	c.queue, c.keys, c.drops = nil, map[coalesceKey]*errItem{}, 0
	c.held, c.heldBytes, c.heldDrops = nil, 0, 0
	c.mu.Unlock()
}

// queued is the number of items waiting to be sent.
func (c *client) queued() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue)
}

// take removes up to maxBatch items as a new batch, or returns nil when none are queued.
func (c *client) take() *batch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return nil
	}
	n := min(len(c.queue), maxBatch)
	b := &batch{id: newBatchID(), dropped: c.drops, epoch: c.epoch.Load()}
	for _, it := range c.queue[:n] {
		if it.Count <= 1 {
			it.Count = 0 // count 1 is the default and is left out
		}
		b.errors = append(b.errors, *it)
		delete(c.keys, keyOf(it))
	}
	c.queue = c.queue[n:]
	c.drops = 0
	return b
}
