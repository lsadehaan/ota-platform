package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
)

// PlannerPublisher satisfies planner.Publisher.
type PlannerPublisher struct {
	ch chan<- CardEvent
}

func NewPlannerPublisher(ch chan<- CardEvent) *PlannerPublisher {
	return &PlannerPublisher{ch: ch}
}

func (p *PlannerPublisher) Publish(ctx context.Context, message interface{}) error {
	msg, ok := message.(CardEvent)
	if !ok {
		return fmt.Errorf("PlannerPublisher: expected CardEvent, got %T", message)
	}
	select {
	case p.ch <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RunnableCampaign is a running campaign with cards to send.
type RunnableCampaign struct {
	ID         string
	Throttle   int // SMS per second, 0: none
	SendWindow json.RawMessage
}
