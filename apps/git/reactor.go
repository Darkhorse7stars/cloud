package git

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
)

// reactor.go is the ONE durable client every git-lifecycle reactor rides.
//
// cloud.EmitLifecycle fans a fact out to subscribers in-process, which is the right
// shape for deciding WHETHER to act — but not for the acting. Work done inline in a
// subscriber dies with the process, so a deploy landing during a rolling upgrade lost
// its Slack notice with nothing to retry it. Every reactor therefore ENQUEUES onto the
// ONE embedded hanzoai/tasks engine (cloud.EmbeddedTasks) — the unified durable queue,
// there is no second async system (tasks/CONTRACT) — and a worker drains it with
// retry/backoff.
//
// This file holds the part that is identical for every reactor: dial the engine,
// register the queue's workflow + activities on a worker, start it once per process,
// and memoize the client. A reactor contributes only what differs — its queue name,
// its workflow, its activities, and the idempotency key for one fact.

// errEngineNotReady is the fail-soft signal: the embedded engine is nil until
// installDurableIngest runs (after UseAll). A reactor that sees it does its work inline
// instead — the same contract ai's durable ingest uses — so no reactor is ever dark;
// the engine only upgrades it from best-effort-inline to durable-retryable.
var errEngineNotReady = errors.New("tasks engine not ready")

// errQueueBusy is returned when the queue already has maxEnqueueConcurrency
// ExecuteWorkflow RPCs in flight so a stalled ZAP transport cannot pile up
// unbounded goroutines on lifecycle bursts.
var errQueueBusy = errors.New("tasks enqueue queue saturated")

const (
	// enqueueTimeout caps each ExecuteWorkflow enqueue RPC so a stalled ZAP
	// transport cannot wedge lifecycle goroutines forever.
	enqueueTimeout = 10 * time.Second
	// maxEnqueueConcurrency bounds concurrent ExecuteWorkflow RPCs per queue.
	maxEnqueueConcurrency = 16
)

// queue is one reactor's durable task queue: its name, the workflow it starts, and the
// activities that workflow executes. Declare one package-level value per reactor; the
// zero value is not usable.
type queue struct {
	name string // <service>-<purpose>
	wf   any    // the workflow func this queue starts
	acts []any  // the activity funcs that workflow executes

	mu  sync.Mutex
	cli tasksclient.Client
	sem chan struct{}
}

func (q *queue) slots() chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.sem == nil {
		q.sem = make(chan struct{}, maxEnqueueConcurrency)
	}
	return q.sem
}

// start begins the queue's workflow for one fact, keyed by id. ExecuteWorkflow is
// idempotent on the id, so the same fact enqueued twice is ONE execution and a
// redelivery is a no-op — every caller keys id on the fact itself, never on time.
func (q *queue) start(ctx context.Context, id string, in any) error {
	cli, err := q.client()
	if err != nil {
		return err
	}
	return q.startWith(ctx, cli, id, in)
}

func (q *queue) startWith(ctx context.Context, cli tasksclient.Client, id string, in any) error {
	slots := q.slots()
	select {
	case slots <- struct{}{}:
	default:
		return errQueueBusy
	}
	defer func() { <-slots }()

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, enqueueTimeout)
		defer cancel()
	}
	_, err := cli.ExecuteWorkflow(ctx, tasksclient.StartWorkflowOptions{
		ID:        id,
		TaskQueue: q.name,
	}, q.wf, in)
	return err
}

// client lazily dials the embedded engine and starts this queue's worker, once per
// process, memoizing the client.
//
// Dialed on the always-registered `default` namespace: the embedded engine registers
// only `default` at boot and does not lazily create namespaces, so dialing a per-org
// namespace would leave the worker polling one that does not exist. Isolation rides in
// the workflow INPUT instead — every input carries Org — exactly as ai's durable
// ingest does.
func (q *queue) client() (tasksclient.Client, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.cli != nil {
		return q.cli, nil
	}
	eng := cloud.EmbeddedTasks()
	if eng == nil {
		return nil, errEngineNotReady
	}
	cli, err := tasksclient.Dial(tasksclient.Options{
		Address:   eng.Address(),
		Namespace: "default",
	})
	if err != nil {
		return nil, fmt.Errorf("%s dial engine: %w", q.name, err)
	}
	w := tasksworker.New(cli, q.name, tasksworker.Options{})
	w.RegisterWorkflow(q.wf)
	for _, a := range q.acts {
		w.RegisterActivity(a)
	}
	if err := w.Start(); err != nil {
		cli.Close()
		return nil, fmt.Errorf("%s worker start: %w", q.name, err)
	}
	q.cli = cli
	return cli, nil
}
