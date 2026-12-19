package cloud

// The audit spool — what keeps a trail outage from refusing every request.
//
// AU-5 stands: a security-relevant request is recorded before it runs, and a request
// whose record cannot be made DURABLE is refused. What changes is what "durable"
// asks of the trail. The chain is one SQLite file held by one process, so a request
// refused whenever that holder was stalled or restarting refused every audited
// request in the deployment, free models included (503 audit_unavailable). Now a
// record the holder cannot take is enqueued on the ONE embedded Tasks engine
// (EmbeddedTasks, the unified durable queue — there is no second one), whose
// workflow appends it to the chain with retry until the holder answers. The request
// is accepted once the record is durably queued, and refused (503) only when it
// cannot be.
//
// ONE RECORD, ONE EXECUTION. The workflow id is the request id and the record's
// result, and ExecuteWorkflow is idempotent on the id, so a record enqueued twice is
// one execution. The activity may still run twice if the holder commits and its
// answer is lost, so it asks the chain for the record (same instant, request id,
// action and result) before appending and treats a hit as done.
//
// ORDER. The chain orders by commit, so a spooled record lands after records the
// holder took while it was behind it. Every record carries the time of the action it
// describes, stamped before it was queued and kept by the holder, so the timeline is
// intact and the hash chain still detects deletion or alteration.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"hanzo.ai/cloud/sdk/audit"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/sdk/temporal"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
	"hanzo.ai/tasks/pkg/sdk/workflow"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

const auditQueue = "audit-append"

// errSpoolNotReady means the embedded engine is not installed (it is installed after
// the app is mounted): the record cannot be made durable and the request is refused.
var errSpoolNotReady = errors.New("audit spool: tasks engine not ready")

// spoolEngine is the engine the spool rides; a package var ONLY so a test can hand it
// one of its own (mirrors apps/git tasksEngineOverride).
var spoolEngine = EmbeddedTasks

// spoolRecorder is the recorder the drain appends to: the one AuditTrail was built on.
var spoolRecorder atomic.Pointer[audit.Recorder]

// spool is the process's durable client for the audit queue.
type spool struct {
	mu  sync.Mutex
	eng *tasksengine.Embedded
	cli tasksclient.Client
}

var auditSpool = &spool{}

func (s *spool) client() (tasksclient.Client, error) {
	eng := spoolEngine()
	if eng == nil {
		return nil, errSpoolNotReady
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cli != nil && s.eng == eng {
		return s.cli, nil
	}
	if s.cli != nil {
		s.cli.Close()
		s.cli = nil
	}
	cli, err := tasksclient.Dial(tasksclient.Options{Address: eng.Address(), Namespace: "default"})
	if err != nil {
		return nil, fmt.Errorf("audit spool: dial engine: %w", err)
	}
	w := tasksworker.New(cli, auditQueue, tasksworker.Options{})
	w.RegisterWorkflow(AuditAppendWorkflow)
	w.RegisterActivity(AuditAppendActivity)
	if err := w.Start(); err != nil {
		cli.Close()
		return nil, fmt.Errorf("audit spool: worker start: %w", err)
	}
	s.eng, s.cli = eng, cli
	return cli, nil
}

// enqueue makes rec durable for the drain. It returns nil only once the engine holds it.
func (s *spool) enqueue(ctx context.Context, rec audit.Record) error {
	cli, err := s.client()
	if err != nil {
		return err
	}
	id := "audit.append:" + spoolKey(rec)
	_, err = cli.ExecuteWorkflow(ctx, tasksclient.StartWorkflowOptions{ID: id, TaskQueue: auditQueue}, AuditAppendWorkflow, rec)
	return err
}

// spoolKey names one record: its request and its result. A record with no request
// id cannot be told from another, so it takes a fresh key and is never deduplicated.
func spoolKey(rec audit.Record) string {
	if rec.RequestID == "" {
		return uuid.NewString()
	}
	return rec.RequestID + ":" + rec.Outcome.Result
}

// AuditAppendWorkflow drains one spooled record into the chain, retrying until the
// holder takes it. Exported for worker registration; not called directly.
func AuditAppendWorkflow(ctx workflow.Context, rec audit.Record) error {
	actCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second, // unlimited attempts: the record is owed
		},
	})
	return workflow.ExecuteActivity(actCtx, AuditAppendActivity, rec).Get(actCtx, nil)
}

// AuditAppendActivity appends rec to the chain unless the chain already holds it.
// Exported for worker registration; not called directly.
func AuditAppendActivity(ctx context.Context, rec audit.Record) error {
	r := spoolRecorder.Load()
	if r == nil {
		return errors.New("audit spool: no recorder")
	}
	rows, _, err := r.Query(ctx, audit.Filter{Since: rec.Time, Until: rec.Time, Limit: 1000})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.RequestID == rec.RequestID && row.Action == rec.Action && row.Outcome.Result == rec.Outcome.Result && row.Time.Equal(rec.Time) {
			return nil
		}
	}
	_, err = r.Append(ctx, rec)
	return err
}

// appendRecord is the trail write of every audited request: the chain first, and the
// spool when the chain cannot take the record. Critical security mutations pass
// sync=true to force an immediate synchronous database commit; high-frequency
// read/authz/non-critical audit events pass sync=false to enqueue through the
// durable WAL batcher (<100 µs hot path, <= 5ms flush). The error is the chain's,
// returned only when the record is durable nowhere.
func appendRecord(ctx context.Context, rec *audit.Recorder, r audit.Record, sync bool) error {
	r.Time = time.Now().UTC()
	var err error
	if sync {
		_, err = rec.AppendSync(ctx, r)
	} else {
		err = rec.AppendAsync(ctx, r)
	}
	if err == nil {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if qerr := auditSpool.enqueue(qctx, r); qerr != nil {
		return errors.Join(err, qerr)
	}
	return nil
}
