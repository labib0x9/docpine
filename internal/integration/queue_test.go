//go:build integration

package integration

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/labib0x9/docpine/internal/queue"
)

func TestQueueDeliversJobsAndEvents(t *testing.T) {
	e := env(t)
	client, err := queue.New(e.rabbitURL, uniqueName(t, "jobs"), uniqueName(t, "events"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	events := make(chan queue.LabEvent, 1)
	go func() {
		_ = client.ConsumeEvents(ctx, func(_ context.Context, event queue.LabEvent) error {
			events <- event
			return nil
		})
	}()
	jobs := make(chan int64, 1)
	go func() {
		_ = client.Consume(ctx, func(_ context.Context, runID int64) error {
			jobs <- runID
			return nil
		})
	}()

	if err := client.Publish(ctx, 42); err != nil {
		t.Fatal(err)
	}
	select {
	case runID := <-jobs:
		if runID != 42 {
			t.Fatalf("run id = %d", runID)
		}
	case <-ctx.Done():
		t.Fatal("job not delivered")
	}

	// The event queue is bound asynchronously; publish until it arrives.
	deadline := time.After(10 * time.Second)
	for {
		if err := client.PublishEvent(ctx, queue.LabEvent{RunID: 42, Type: "output", Data: "hi"}); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-events:
			if event.RunID != 42 || event.Data != "hi" {
				t.Fatalf("event = %+v", event)
			}
			return
		case <-time.After(200 * time.Millisecond):
		case <-deadline:
			t.Fatal("event not delivered")
		}
	}
}

func TestQueueDropsPoisonJobAfterOneRetry(t *testing.T) {
	e := env(t)
	client, err := queue.New(e.rabbitURL, uniqueName(t, "jobs"), uniqueName(t, "events"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	attempts := 0
	go func() {
		_ = client.Consume(ctx, func(context.Context, int64) error {
			mu.Lock()
			attempts++
			mu.Unlock()
			return errors.New("always fails")
		})
	}()
	if err := client.Publish(ctx, 7); err != nil {
		t.Fatal(err)
	}

	// Give a looping message plenty of time to show up as extra attempts.
	time.Sleep(3 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d; want 2 (first try + one redelivery)", attempts)
	}
}
