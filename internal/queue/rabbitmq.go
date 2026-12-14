package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	DefaultQueue          = "docpine.lab.runs"
	DefaultEventsExchange = "docpine.lab.events"
)

const (
	minReconnectDelay = 500 * time.Millisecond
	maxReconnectDelay = 30 * time.Second
)

type Job struct {
	RunID int64 `json:"run_id"`
}

type LabEvent struct {
	RunID int64  `json:"run_id"`
	Type  string `json:"type"`
	Data  string `json:"data"`
}

type Handler func(context.Context, int64) error

type EventHandler func(context.Context, LabEvent) error

// Client publishes jobs and events and consumes them. It reconnects on its
// own after the broker connection drops: publishes retry once on a fresh
// channel, and the consume loops re-establish their subscriptions with
// exponential backoff until their context is cancelled.
type Client struct {
	url            string
	queueName      string
	eventsExchange string

	mu        sync.Mutex
	conn      *amqp.Connection
	publishCh *amqp.Channel
	closed    bool
}

// New connects and declares the topology. The initial connection must
// succeed so misconfiguration fails fast at startup.
func New(url, queueName, eventsExchange string) (*Client, error) {
	if url == "" {
		url = "amqp://docpine:docpine@localhost:5672/"
	}
	if queueName == "" {
		queueName = DefaultQueue
	}
	if eventsExchange == "" {
		eventsExchange = DefaultEventsExchange
	}
	c := &Client{url: url, queueName: queueName, eventsExchange: eventsExchange}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.connectionLocked(); err != nil {
		return nil, err
	}
	return c, nil
}

// connectionLocked returns a live connection, dialing and declaring the
// topology if the current one is gone. c.mu must be held.
func (c *Client) connectionLocked() (*amqp.Connection, error) {
	if c.closed {
		return nil, amqp.ErrClosed
	}
	if c.conn != nil && !c.conn.IsClosed() {
		return c.conn, nil
	}
	conn, err := amqp.Dial(c.url)
	if err != nil {
		return nil, err
	}
	if err := c.declareTopology(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	c.conn = conn
	c.publishCh = nil
	return conn, nil
}

func (c *Client) declareTopology(conn *amqp.Connection) error {
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if _, err := ch.QueueDeclare(c.queueName, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare queue: %w", err)
	}
	if err := ch.ExchangeDeclare(c.eventsExchange, "fanout", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange: %w", err)
	}
	return nil
}

// channel opens a new channel on a live connection.
func (c *Client) channel() (*amqp.Channel, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn, err := c.connectionLocked()
	if err != nil {
		return nil, err
	}
	return conn.Channel()
}

func (c *Client) publish(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var lastErr error
	for range 2 {
		if c.publishCh == nil || c.publishCh.IsClosed() {
			conn, err := c.connectionLocked()
			if err != nil {
				return err
			}
			ch, err := conn.Channel()
			if err != nil {
				return err
			}
			c.publishCh = ch
		}
		lastErr = c.publishCh.PublishWithContext(ctx, exchange, key, false, false, msg)
		if lastErr == nil {
			return nil
		}
		// A dropped connection surfaces as ErrClosed or as a 504 channel
		// error; either way the channel is dead, so retry on a fresh one.
		if !errors.Is(lastErr, amqp.ErrClosed) && !c.publishCh.IsClosed() {
			return lastErr
		}
		c.publishCh = nil
	}
	return lastErr
}

func (c *Client) Publish(ctx context.Context, runID int64) error {
	body, err := json.Marshal(Job{RunID: runID})
	if err != nil {
		return err
	}
	return c.publish(ctx, "", c.queueName, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Body:         body,
	})
}

func (c *Client) PublishEvent(ctx context.Context, event LabEvent) error {
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return c.publish(ctx, c.eventsExchange, "", amqp.Publishing{
		ContentType: "application/json",
		Body:        body,
	})
}

// Consume processes jobs until ctx is cancelled, reconnecting as needed.
//
// Ack policy: success is acked; a malformed message is dropped; a failure
// while shutting down is requeued for another worker; any other failure is
// requeued once, and dropped (and logged) if it fails again on redelivery,
// so a poison message cannot loop forever.
func (c *Client) Consume(ctx context.Context, handle Handler) error {
	return c.retryLoop(ctx, "jobs", func() error { return c.consumeJobs(ctx, handle) })
}

func (c *Client) consumeJobs(ctx context.Context, handle Handler) error {
	ch, err := c.channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := ch.Qos(1, 0, false); err != nil {
		return err
	}
	deliveries, err := ch.Consume(c.queueName, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case delivery, ok := <-deliveries:
			if !ok {
				return amqp.ErrClosed
			}
			handleDelivery(ctx, delivery, handle)
		}
	}
}

// acknowledger is the subset of amqp.Delivery used to settle a message.
type acknowledger interface {
	Ack(multiple bool) error
	Nack(multiple, requeue bool) error
}

func handleDelivery(ctx context.Context, delivery amqp.Delivery, handle Handler) {
	settle(ctx, &delivery, delivery.Body, delivery.Redelivered, handle)
}

func settle(ctx context.Context, ack acknowledger, body []byte, redelivered bool, handle Handler) {
	var job Job
	if err := json.Unmarshal(body, &job); err != nil || job.RunID <= 0 {
		slog.Warn("dropping malformed job", "body", string(body))
		_ = ack.Nack(false, false)
		return
	}
	err := handle(ctx, job.RunID)
	switch {
	case err == nil:
		_ = ack.Ack(false)
	case ctx.Err() != nil:
		_ = ack.Nack(false, true)
	case redelivered:
		slog.Error("dropping job after retry", "run_id", job.RunID, "error", err)
		_ = ack.Nack(false, false)
	default:
		slog.Warn("job failed, requeueing once", "run_id", job.RunID, "error", err)
		_ = ack.Nack(false, true)
	}
}

// ConsumeEvents streams lab events from the fanout exchange until ctx is
// cancelled, reconnecting as needed. Events published while disconnected
// are lost; persisted run state remains authoritative.
func (c *Client) ConsumeEvents(ctx context.Context, handle EventHandler) error {
	return c.retryLoop(ctx, "events", func() error { return c.consumeEvents(ctx, handle) })
}

func (c *Client) consumeEvents(ctx context.Context, handle EventHandler) error {
	ch, err := c.channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	queue, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		return err
	}
	// QueueBind(queue, routingKey, exchange, ...): fanout ignores the key.
	if err := ch.QueueBind(queue.Name, "", c.eventsExchange, false, nil); err != nil {
		return err
	}
	deliveries, err := ch.Consume(queue.Name, "", true, true, false, false, nil)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case delivery, ok := <-deliveries:
			if !ok {
				return amqp.ErrClosed
			}
			var event LabEvent
			if err := json.Unmarshal(delivery.Body, &event); err != nil {
				continue
			}
			if err := handle(ctx, event); err != nil {
				slog.Warn("event handler failed", "run_id", event.RunID, "error", err)
			}
		}
	}
}

func (c *Client) retryLoop(ctx context.Context, name string, run func() error) error {
	delay := minReconnectDelay
	for {
		started := time.Now()
		err := run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.isClosed() {
			return amqp.ErrClosed
		}
		if time.Since(started) > maxReconnectDelay {
			delay = minReconnectDelay
		}
		slog.Warn("rabbitmq consumer disconnected, reconnecting", "consumer", name, "error", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, maxReconnectDelay)
	}
}

func (c *Client) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.publishCh != nil {
		_ = c.publishCh.Close()
	}
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}
