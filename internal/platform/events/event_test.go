package events

import (
	"encoding/json"
	"testing"
)

func TestEvent_Validate(t *testing.T) {
	valid := Event{
		EventID:       "11111111-1111-1111-1111-111111111111",
		EventType:     "project.created",
		AggregateType: "Project",
		AggregateID:   "p-1",
		Payload:       json.RawMessage(`{"name":"x"}`),
	}

	tests := []struct {
		name    string
		mutate  func(*Event)
		wantErr bool
	}{
		{"valid", func(*Event) {}, false},
		{"missing event_id", func(e *Event) { e.EventID = "" }, true},
		{"malformed event_id", func(e *Event) { e.EventID = "not-a-uuid" }, true},
		{"missing event_type", func(e *Event) { e.EventType = "" }, true},
		{"missing aggregate_type", func(e *Event) { e.AggregateType = "" }, true},
		{"missing aggregate_id", func(e *Event) { e.AggregateID = "" }, true},
		{"empty payload", func(e *Event) { e.Payload = nil }, true},
		{"invalid json payload", func(e *Event) { e.Payload = json.RawMessage(`{bad`) }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := valid
			tt.mutate(&e)
			err := e.Validate()
			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestEvent_WithDefaults(t *testing.T) {
	e := Event{}.withDefaults()
	if e.EventVersion != 1 {
		t.Errorf("EventVersion = %d, want 1", e.EventVersion)
	}
	if e.OccurredAt.IsZero() {
		t.Error("OccurredAt should be set")
	}
}
