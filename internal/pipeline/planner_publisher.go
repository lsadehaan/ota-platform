package pipeline

import (
	"context"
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
