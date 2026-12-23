package upstate

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
)

// hookCtx runs a hook whenever the sender's turn is waited for (Flush selects on Done).
type hookCtx struct {
	context.Context
	hook func()
}

func (h hookCtx) Done() <-chan struct{} {
	h.hook()
	return h.Context.Done()
}

// rejecting answers 422 to every report; posted is closed when the first one arrives.
func rejecting(t *testing.T) (f *fakeUpstate, posted, answer chan struct{}) {
	f = newFake(t)
	posted, answer = make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.status = func(int) int {
		once.Do(func() { close(posted) })
		<-answer
		return http.StatusUnprocessableEntity
	}
	return f, posted, answer
}

func wantLost(t *testing.T, err error) {
	t.Helper()
	var lost *lostError
	if !errors.As(err, &lost) {
		t.Fatalf("Flush = %v, want the rejection", err)
	}
}

// The background sender already has the batch when Flush is called.
func TestFlushReportsARejectionOfASendInFlight(t *testing.T) {
	f, posted, answer := rejecting(t)
	c := configure(t, f)
	Notify(errors.New("boom"), nil)
	c.kick <- struct{}{}
	<-posted

	var once sync.Once
	err := Flush(hookCtx{context.Background(), func() { once.Do(func() { close(answer) }) }})
	wantLost(t, err)

	// Only sends since the call count.
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Just after start the answer wakes the background sender, which wins on purpose.
func TestStartupFlushReportsARejectionWhenTheBackgroundSenderWins(t *testing.T) {
	f, posted, answer := rejecting(t)
	close(answer)
	c := starting(t, f)
	Notify(errors.New("fatal at boot"), nil)

	err := Flush(hookCtx{context.Background(), func() {
		if c.known.Load() {
			<-posted
		}
	}})
	wantLost(t, err)
}
