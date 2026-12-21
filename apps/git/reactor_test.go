package git

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
)

type blockingTasksClient struct {
	tasksclient.Client
	entered chan struct{}
	release chan struct{}
}

func (b *blockingTasksClient) ExecuteWorkflow(ctx context.Context, _ tasksclient.StartWorkflowOptions, _ any, _ ...any) (tasksclient.WorkflowRun, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestQueueStartBoundsConcurrencyAndRespectsDeadline(t *testing.T) {
	q := &queue{name: "test-queue"}
	cli := &blockingTasksClient{
		entered: make(chan struct{}, maxEnqueueConcurrency+4),
		release: make(chan struct{}),
	}

	var wg sync.WaitGroup
	for i := range maxEnqueueConcurrency {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = q.startWith(ctx, cli, "id", i)
		}(i)
	}
	for range maxEnqueueConcurrency {
		select {
		case <-cli.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for enqueue slots to fill")
		}
	}

	// Next enqueue must fail fast with errQueueBusy instead of leaking a goroutine.
	if err := q.startWith(context.Background(), cli, "overflow", nil); !errors.Is(err, errQueueBusy) {
		t.Fatalf("overflow startWith err = %v; want errQueueBusy", err)
	}

	close(cli.release)
	wg.Wait()

	// After slots drain, a stalled RPC must honor ctx deadline cleanly.
	stalled := &blockingTasksClient{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := q.startWith(ctx, stalled, "slow", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled startWith err = %v; want context.DeadlineExceeded", err)
	}
}
