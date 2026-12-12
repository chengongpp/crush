package dsh

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// eventReconnectDelay is the pause before re-opening the forwarded-event
// stream after a carrier failure.
const eventReconnectDelay = 2 * time.Second

// Remote events are the Host's forwarded Cordis events. The host sends either
// one-way `emit` frames or Agent-scoped `waterfall` frames the answering
// client must settle with a $events/result RPC.

// EventKind distinguishes the forwarded-event frame types.
type EventKind string

const (
	EventReady     EventKind = "ready"
	EventEmit      EventKind = "emit"
	EventWaterfall EventKind = "waterfall"
	EventCancel    EventKind = "cancel"
)

// RemoteEvent is one parsed forwarded-event frame.
type RemoteEvent struct {
	Kind EventKind
	// Event is the forwarded event name (emit and waterfall).
	Event string
	// Args are the host event arguments for emit frames.
	Args []json.RawMessage
	// EventID correlates a waterfall with its answer.
	EventID string
	// AgentID is the Agent (session) identity a waterfall belongs to.
	AgentID string
	// Request is the JSON request object of a waterfall (without the live
	// Agent object).
	Request json.RawMessage
	// ClientID is the event-stream generation identity from the ready frame.
	ClientID string
	// Home is the host home directory reported with the ready frame.
	Home string
}

// EventStream subscribes to the host's forwarded events and answers
// waterfalls. It reconnects automatically after socket loss.
type EventStream struct {
	c        *Client
	onEvent  func(RemoteEvent)
	clientID string
	stream   *Stream
}

// Subscribe opens the $events stream. onEvent is invoked for every frame in
// arrival order; a ready frame establishes the generation id used for
// waterfall answers.
func (c *Client) Subscribe(ctx context.Context, onEvent func(RemoteEvent)) (*EventStream, error) {
	es := &EventStream{c: c, onEvent: onEvent}
	if err := es.connect(ctx); err != nil {
		return nil, err
	}
	go es.loop(ctx)
	return es, nil
}

func (es *EventStream) connect(ctx context.Context) error {
	s, err := es.c.OpenStream(ctx, "$events", nil)
	if err != nil {
		return err
	}
	es.stream = s
	// Wait for the ready frame so callers know the generation id before
	// relying on waterfall answers.
	first, ok := <-s.Frames()
	if !ok {
		return fmt.Errorf("dsh: $events stream closed before ready")
	}
	if first.Err != nil {
		return first.Err
	}
	var ready struct {
		Type     string `json:"type"`
		ClientID string `json:"clientId"`
		Host     struct {
			Home string `json:"home"`
		} `json:"host"`
	}
	if err := json.Unmarshal(first.Value, &ready); err != nil {
		return fmt.Errorf("dsh: decode ready frame: %w", err)
	}
	if ready.Type != "ready" {
		return fmt.Errorf("dsh: unexpected $events opening frame %q", ready.Type)
	}
	es.clientID = ready.ClientID
	if es.onEvent != nil {
		es.onEvent(RemoteEvent{Kind: EventReady, ClientID: ready.ClientID, Home: ready.Host.Home})
	}
	return nil
}

func (es *EventStream) loop(ctx context.Context) {
	for {
		stream := es.stream
		if stream == nil {
			return
		}
		for frame := range stream.frames {
			if frame.End {
				break
			}
			es.handle(frame)
		}
		if ctx.Err() != nil {
			return
		}
		// Reconnect with a short backoff. The follow stream is repaired
		// separately by its consumer.
		select {
		case <-ctx.Done():
			return
		case <-time.After(eventReconnectDelay):
		}
		if err := es.connect(ctx); err != nil {
			continue
		}
	}
}

func (es *EventStream) handle(frame StreamFrame) {
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(frame.Value, &probe); err != nil {
		return
	}
	switch probe.Type {
	case "emit":
		var f struct {
			Type  string            `json:"type"`
			Event string            `json:"event"`
			Args  []json.RawMessage `json:"args"`
		}
		if err := json.Unmarshal(frame.Value, &f); err != nil {
			return
		}
		if es.onEvent != nil {
			es.onEvent(RemoteEvent{Kind: EventEmit, Event: f.Event, Args: f.Args})
		}
	case "waterfall":
		var f struct {
			Type    string          `json:"type"`
			Event   string          `json:"event"`
			EventID string          `json:"eventId"`
			AgentID string          `json:"agentId"`
			Request json.RawMessage `json:"request"`
		}
		if err := json.Unmarshal(frame.Value, &f); err != nil {
			return
		}
		if es.onEvent != nil {
			es.onEvent(RemoteEvent{
				Kind: EventWaterfall, Event: f.Event, EventID: f.EventID,
				AgentID: f.AgentID, Request: f.Request,
			})
		}
	case "cancel":
		var f struct {
			EventID string `json:"eventId"`
		}
		_ = json.Unmarshal(frame.Value, &f)
		if es.onEvent != nil {
			es.onEvent(RemoteEvent{Kind: EventCancel, EventID: f.EventID})
		}
	case "ready":
		var f struct {
			ClientID string `json:"clientId"`
		}
		_ = json.Unmarshal(frame.Value, &f)
		es.clientID = f.ClientID
	}
}

// Answer resolves a pending waterfall with a result value.
func (es *EventStream) Answer(ctx context.Context, eventID string, value any) error {
	outcome := map[string]any{"kind": "result"}
	if value != nil {
		outcome["value"] = value
	}
	return es.c.callEventResult(ctx, es.clientID, eventID, outcome)
}

// Delegate passes a pending waterfall to the next answerer.
func (es *EventStream) Delegate(ctx context.Context, eventID string) error {
	return es.c.callEventResult(ctx, es.clientID, eventID, map[string]any{"kind": "next"})
}

func (c *Client) callEventResult(ctx context.Context, clientID, eventID string, outcome map[string]any) error {
	_, err := c.Call(ctx, "$events/result", map[string]any{
		"clientId": clientID,
		"eventId":  eventID,
		"outcome":  outcome,
	})
	return err
}
