package main

import (
	"context"
	"slices"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// The deletion mutex serializes outgoing operations. The event dispatcher
// must never wait for it while SendAppState reads back WhatsApp state.
type patchObserver struct {
	mu       sync.Mutex
	expected *events.AppState
	matched  chan struct{}
}

func (o *patchObserver) observe(e *events.AppState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.expected != nil && slices.Equal(e.Index, o.expected.Index) && proto.Equal(e.SyncActionValue, o.expected.SyncActionValue) {
		close(o.matched)
		o.expected = nil
	}
}

// An echo proves the matching state mutation was synchronized. It does
// not prove any particular device has applied the deletion.
func (o *patchObserver) send(ctx context.Context, p appstate.PatchInfo, send func(context.Context, appstate.PatchInfo) error) (bool, error) {
	p.Timestamp = time.Now()
	m := p.Mutations[0]
	expected := &events.AppState{Index: slices.Clone(m.Index), SyncActionValue: proto.CloneOf(m.Value)}
	expected.Timestamp = new(p.Timestamp.UnixMilli())
	matched := make(chan struct{})
	o.mu.Lock()
	o.expected, o.matched = expected, matched
	o.mu.Unlock()
	defer func() { o.mu.Lock(); o.expected = nil; o.matched = nil; o.mu.Unlock() }()
	if err := send(ctx, p); err != nil {
		return false, err
	}
	select {
	case <-matched:
		return true, nil
	case <-ctx.Done():
	case <-time.After(300 * time.Millisecond):
	}
	return false, nil
}
