package task

import (
	"errors"
	"testing"
)

func TestTransitions(t *testing.T) {
	allowed := []struct{ from, to State }{
		{Pending, Implementing},
		{Pending, Researching},
		{Pending, Cancelled},
		{Researching, Implementing},
		{Implementing, Verifying},
		{Implementing, Completed},
		{Implementing, CreatingPR},
		{Verifying, Implementing},
		{Verifying, CreatingPR},
		{CreatingPR, Completed},
		{WaitingApproval, CreatingPR},
		{Failed, Pending},
		{Cancelled, Pending},
	}
	for _, c := range allowed {
		if !CanTransition(c.from, c.to) {
			t.Errorf("%s -> %s should be allowed", c.from, c.to)
		}
	}

	denied := []struct{ from, to State }{
		{Completed, Pending},
		{Completed, Failed},
		{Pending, Completed},
		{Pending, Failed},
		{Failed, Implementing},
		{Implementing, Pending},
		{Implementing, Implementing},
	}
	for _, c := range denied {
		if CanTransition(c.from, c.to) {
			t.Errorf("%s -> %s should be denied", c.from, c.to)
		}
	}
}

func TestEveryNonTerminalStateCanBeCancelled(t *testing.T) {
	for _, s := range AllStates {
		if s.Terminal() {
			continue
		}
		if !CanTransition(s, Cancelled) {
			t.Errorf("%s cannot be cancelled", s)
		}
	}
}

func TestAllStatesAreDefined(t *testing.T) {
	for _, s := range AllStates {
		if !s.Valid() {
			t.Errorf("%s missing from transition table", s)
		}
		for _, to := range transitions[s] {
			if !to.Valid() {
				t.Errorf("%s -> unknown state %s", s, to)
			}
		}
	}
	if State("BOGUS").Valid() {
		t.Error("unknown state reported valid")
	}
}

func TestCheckTransition(t *testing.T) {
	err := CheckTransition(Completed, Pending)
	var inv *ErrInvalidTransition
	if !errors.As(err, &inv) || inv.From != Completed || inv.To != Pending {
		t.Fatalf("got %v", err)
	}
	if err := CheckTransition(Pending, Implementing); err != nil {
		t.Fatal(err)
	}
}
