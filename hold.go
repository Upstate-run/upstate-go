package upstate

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Right after start the reporter does not know whether error reporting is on. Errors from
// that time, scrubbed like any other, are held in memory: released when Upstate says on,
// thrown away when it says off or has not answered within the wait. Nothing held is sent.
const (
	maxHeld        = 20
	maxHeldBytes   = 64 << 10
	defaultHoldFor = 30 * time.Second // the first check (after 2 s) and its 10 s timeout fit
)

// capturing reports whether an error is worth building: reporting is on, or it is not yet
// known and the wait is not over.
func (c *client) capturing() bool {
	if c.enabled() {
		return true
	}
	if c.errorsMode != ErrorsAuto || !c.possible() || c.stopped.Load() || c.known.Load() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Before(c.holdUntil)
}

// hold keeps one error until the setting is known.
func (c *client) hold(it *errItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.holdLocked(it)
}

// holdLocked counts a repeat, and past either limit drops the new error: the first ones
// after start are the ones that explain a bad boot. c.mu is held.
func (c *client) holdLocked(it *errItem) {
	if !time.Now().Before(c.holdUntil) {
		return
	}
	key := keyOf(it)
	for _, waiting := range c.held {
		if keyOf(waiting) == key {
			waiting.Count = min(waiting.Count+1, maxCount)
			return
		}
	}
	it.Count = 1
	encoded, err := json.Marshal(it)
	if err != nil || len(c.held) >= maxHeld || c.heldBytes+len(encoded) > maxHeldBytes {
		c.heldDrops++
		return
	}
	c.held = append(c.held, it)
	c.heldBytes += len(encoded)
}

// release moves the held errors to the queue (empty until now) and wakes the sender.
func (c *client) release() {
	c.mu.Lock()
	c.known.Store(true)
	held := c.held
	drops := c.heldDrops
	c.held, c.heldBytes, c.heldDrops = nil, 0, 0
	if !time.Now().Before(c.holdUntil) {
		held, drops = nil, 0
	}
	// They take their places in this minute's limit, like errors reported now.
	if minute := time.Now().Unix() / 60; minute != c.window {
		c.window, c.inWin = minute, 0
	}
	c.inWin += len(held)
	for _, it := range held {
		c.queue = append(c.queue, it)
		c.keys[keyOf(it)] = it
	}
	c.drops += drops
	c.mu.Unlock()
	if len(held) > 0 {
		select {
		case c.kick <- struct{}{}:
		default:
		}
	}
}

// expireHeld frees what was held once the wait is over.
func (c *client) expireHeld() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held, c.heldBytes, c.heldDrops = nil, 0, 0
}

func (c *client) heldCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.held)
}

// settle is for Flush just after start: with errors held, it asks for the setting itself,
// within ctx, instead of returning as if there were nothing to send.
func (c *client) settle(ctx context.Context) error {
	if c.heldCount() == 0 {
		return nil
	}
	mode, _, outcome := c.fetchSettings(ctx)
	switch outcome {
	case settingsOK:
		c.setMode(mode)
	case settingsRejected:
		c.setMode(modeOff)
	default:
		if c.known.Load() {
			return nil // the background check got the answer meanwhile
		}
		return errors.New("upstate: reports not sent: Upstate has not said whether error reporting is on")
	}
	return nil
}
