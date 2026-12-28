package golem

import (
	"errors"
	"testing"
)

func TestTransferStages(t *testing.T) {
	var calls string
	failure := errors.New("validation failed")
	cleanup := errors.New("cleanup failed")
	stages := transferStages{
		{validate: func() error { calls += "a"; return nil }, rollback: func() error { calls += "A"; return nil }, commit: func() { calls += "1" }, after: func() { calls += "3" }},
		{},
		{validate: func() error { calls += "b"; return failure }, rollback: func() error { calls += "B"; return cleanup }, commit: func() { calls += "2" }, after: func() { calls += "4" }},
	}
	if !errors.Is(stages.validate(), failure) || !errors.Is(stages.rollback(), cleanup) || calls != "abBA" {
		t.Fatalf("validation or rollback order: %q", calls)
	}
	calls = ""
	stages[2].validate = nil
	if err := stages.validate(); err != nil {
		t.Fatal(err)
	}
	stages.commit()
	stages.after()
	if calls != "a1234" {
		t.Fatalf("commit and notification order: %q", calls)
	}
}
