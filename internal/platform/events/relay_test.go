package events

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"
)

// fakeStore is an in-memory Store for relay unit tests.
type fakeStore struct {
	mu        sync.Mutex
	events    []Event
	delivered map[int64]bool
	failures  map[int64]int
}

func newFakeStore(evs ...Event) *fakeStore {
	return &fakeStore{
		events:    evs,
		delivered: make(map[int64]bool),
		failures:  make(map[int64]int),
	}
}

func (f *fakeStore) FetchUndelivered(_ context.Context, limit int) ([]Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Event
	for _, e := range f.events {
		if !f.delivered[e.ID] {
			out = append(out, e)
		}
		if len(out) >= limit {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeStore) MarkDelivered(_ context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		f.delivered[id] = true
	}
	return nil
}

func (f *fakeStore) RecordFailure(_ context.Context, id int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[id]++
	return f.failures[id], nil
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func ev(id int64, aggID, etype string) Event {
	return Event{
		ID:            id,
		EventID:       "e" + aggID + etype,
		EventType:     etype,
		AggregateType: "Agg",
		AggregateID:   aggID,
		Payload:       json.RawMessage(`{}`),
	}
}

func TestRelay_DeliversToTypedSubscriber(t *testing.T) {
	store := newFakeStore(ev(1, "a", "project.created"))
	relay := NewRelay(store, 10*time.Millisecond, 100, quietLogger())

	var got []string
	relay.Subscribe("project.created", func(_ context.Context, e Event) error {
		got = append(got, e.EventID)
		return nil
	})

	n, err := relay.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if n != 1 {
		t.Fatalf("delivered = %d, want 1", n)
	}
	if len(got) != 1 {
		t.Fatalf("subscriber invoked %d times, want 1", len(got))
	}
	if !store.delivered[1] {
		t.Error("event 1 should be marked delivered")
	}
}

func TestRelay_WildcardSubscriberSeesEverything(t *testing.T) {
	store := newFakeStore(ev(1, "a", "x.one"), ev(2, "b", "y.two"))
	relay := NewRelay(store, 10*time.Millisecond, 100, quietLogger())

	var count int
	relay.Subscribe("*", func(_ context.Context, _ Event) error {
		count++
		return nil
	})

	if _, err := relay.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if count != 2 {
		t.Errorf("wildcard invoked %d times, want 2", count)
	}
}

func TestRelay_FailedHandlerLeavesEventUndelivered(t *testing.T) {
	store := newFakeStore(ev(1, "a", "boom"))
	relay := NewRelay(store, 10*time.Millisecond, 100, quietLogger())

	relay.Subscribe("boom", func(_ context.Context, _ Event) error {
		return errors.New("handler failed")
	})

	n, err := relay.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if n != 0 {
		t.Fatalf("delivered = %d, want 0", n)
	}
	if store.delivered[1] {
		t.Error("failed event must NOT be marked delivered (at-least-once retry)")
	}
	if store.failures[1] != 1 {
		t.Errorf("failure count = %d, want 1", store.failures[1])
	}
}

func TestRelay_PreservesPerAggregateOrderingOnFailure(t *testing.T) {
	// a/1 fails -> a/2 (same aggregate) must be held back; b/1 still delivered.
	store := newFakeStore(
		ev(1, "a", "first"),
		ev(2, "a", "second"),
		ev(3, "b", "other"),
	)
	relay := NewRelay(store, 10*time.Millisecond, 100, quietLogger())

	relay.Subscribe("first", func(_ context.Context, _ Event) error {
		return errors.New("fail a/1")
	})
	var secondCalled, otherCalled bool
	relay.Subscribe("second", func(_ context.Context, _ Event) error { secondCalled = true; return nil })
	relay.Subscribe("other", func(_ context.Context, _ Event) error { otherCalled = true; return nil })

	if _, err := relay.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	if secondCalled {
		t.Error("a/2 must be held back while a/1 is undelivered (ordering)")
	}
	if !otherCalled {
		t.Error("b/1 should be delivered (independent aggregate)")
	}
	if store.delivered[2] {
		t.Error("a/2 must not be marked delivered")
	}
	if !store.delivered[3] {
		t.Error("b/1 should be marked delivered")
	}
}

func TestRelay_IdempotentAcrossPolls(t *testing.T) {
	store := newFakeStore(ev(1, "a", "once"))
	relay := NewRelay(store, 10*time.Millisecond, 100, quietLogger())

	var calls int
	relay.Subscribe("once", func(_ context.Context, _ Event) error { calls++; return nil })

	for i := 0; i < 3; i++ {
		if _, err := relay.PollOnce(context.Background()); err != nil {
			t.Fatalf("PollOnce: %v", err)
		}
	}
	if calls != 1 {
		t.Errorf("handler called %d times across 3 polls, want 1 (delivered rows skipped)", calls)
	}
}

func TestRelay_RunStopsOnContextCancel(t *testing.T) {
	store := newFakeStore()
	relay := NewRelay(store, time.Millisecond, 100, quietLogger())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- relay.Run(ctx) }()

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not stop within 1s of cancel")
	}
}
