package events

import (
	"errors"
	"testing"
)

func TestHub_IsolationBoundsAndNonBlocking(t *testing.T) {
	h := NewHub(2, 2)

	chA1, unsubA1, err := h.Subscribe("acct-a")
	if err != nil {
		t.Fatalf("sub A1: %v", err)
	}
	defer unsubA1()
	chA2, unsubA2, err := h.Subscribe("acct-a")
	if err != nil {
		t.Fatalf("sub A2: %v", err)
	}
	defer unsubA2()

	if _, _, err := h.Subscribe("acct-a"); !errors.Is(err, ErrTooManyConnections) {
		t.Fatalf("expected ErrTooManyConnections, got %v", err)
	}

	chB, unsubB, err := h.Subscribe("acct-b")
	if err != nil {
		t.Fatalf("sub B: %v", err)
	}
	defer unsubB()

	// Publish to acct-a should reach A1 and A2, never B.
	ev := Event{Type: "record_updated", RecordID: "rec-1", Kind: "captured"}
	h.Publish("acct-a", ev)

	if got := <-chA1; got != ev {
		t.Fatalf("A1 got %+v, want %+v", got, ev)
	}
	if got := <-chA2; got != ev {
		t.Fatalf("A2 got %+v, want %+v", got, ev)
	}
	select {
	case got := <-chB:
		t.Fatalf("acct-b leaked event: %+v", got)
	default:
	}

	// Overflow buffer must not block.
	for i := 0; i < 10; i++ {
		h.Publish("acct-a", ev)
	}
}
