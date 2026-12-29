// River drives the reconciler through a durable, Postgres-backed job queue,
// replacing the inline tick loop when Postgres is configured. Design:
//
//   - The enqueuer is the level-trigger: every interval it inserts ONE unique job per
//     cluster that still needs work.
//   - A worker executes exactly one idempotent phase per job (reusing reconcileOne). On
//     error the job is retried with River's exponential backoff - no more hot-looping.
//   - Uniqueness is by ClusterID across the *active* states only (NOT Completed), so at
//     most one job per cluster is in flight, yet the next phase can be enqueued once the
//     current one finishes.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
	"github.com/Daniel-Vaz/KaaS-demo/internal/store"
	"github.com/Daniel-Vaz/KaaS-demo/internal/store/postgres"
)

// A stopping worker gives its work back instead of dying with it. A step in flight gets stopGrace to
// finish by itself; one still running then is interrupted, and its job goes straight back on the queue
// for the next worker. stopLimit bounds the whole shutdown and has to stay under the container's own
// stop timeout (120s in deploy/compose.real.yaml and the Helm chart): past that the process is killed
// with its jobs still marked running, and since a cluster has at most one job, nothing else can touch
// those clusters until River rescues them.
const (
	stopGrace = 60 * time.Second
	stopLimit = 110 * time.Second
	// rescueSlack is how far past the job timeout a running job must be before River concludes that
	// its worker died. No live step gets that old, because the timeout ends it, so this only has to
	// cover a tool winding down. It is what a crash or a power cut costs; River's default is an hour.
	rescueSlack = 5 * time.Minute
)

// ReconcileArgs is a durable work item: "advance this cluster one step toward desired state."
type ReconcileArgs struct {
	ClusterID string `json:"cluster_id" river:"unique"`
}

func (ReconcileArgs) Kind() string { return "reconcile_cluster" }

type reconcileWorker struct {
	river.WorkerDefaults[ReconcileArgs]
	rec *Reconciler
}

func (w *reconcileWorker) Work(ctx context.Context, job *river.Job[ReconcileArgs]) error {
	c, err := w.rec.Store.GetCluster(job.Args.ClusterID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil // cluster gone; nothing to do
		}
		return err
	}
	// Advance one phase. Any error bubbles up so River retries with backoff.
	return handBack(ctx, w.rec.reconcileOne(ctx, c))
}

// handBack marks an error as "this worker was stopping" when that is why the step failed, so River
// returns the job to the queue at once instead of counting a failure and backing off. The tool that was
// running only reports being interrupted, so the reason has to come from the context. A step that hit
// the job timeout is a different case and stays an ordinary failure.
func handBack(ctx context.Context, err error) error {
	if err == nil || !errors.Is(ctx.Err(), context.Canceled) {
		return err
	}
	return fmt.Errorf("%w by a stopping worker: %w", context.Canceled, err)
}

// River is the durable-queue orchestrator.
type River struct {
	client   *river.Client[pgx.Tx]
	pool     *pgxpool.Pool // also the leader lease's home (see leader.go)
	rec      *Reconciler
	interval time.Duration
	log      *slog.Logger

	cancel context.CancelFunc // ends the loops below; set by Start
	loops  sync.WaitGroup     // the enqueue and leader loops
}

// NewRiver runs River's own migrations, registers the worker, and builds the client.
func NewRiver(ctx context.Context, pool *pgxpool.Pool, rec *Reconciler, log *slog.Logger, jobTimeout time.Duration) (*River, error) {
	return newRiver(ctx, pool, rec, log, jobTimeout, stopGrace)
}

func newRiver(ctx context.Context, pool *pgxpool.Pool, rec *Reconciler, log *slog.Logger, jobTimeout, grace time.Duration) (*River, error) {
	migrator, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return nil, err
	}
	// Under the same advisory lock as our own schema migrator (internal/store/postgres): every
	// worker replica boots and migrates at once, and two concurrent migrators creating River's
	// tables would leave the loser dead on a duplicate-object error.
	if err := postgres.WithAdvisoryLock(ctx, pool, "river-migrate", func() error {
		_, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
		return err
	}); err != nil {
		return nil, err
	}
	workers := river.NewWorkers()
	river.AddWorker(workers, &reconcileWorker{rec: rec})
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:  map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 10}},
		Workers: workers,
		// A single reconcile phase can legitimately run for minutes - WorkersReady installs the CNI
		// and add-ons with `helm --wait` (each up to 5m), and EnsureNodes uploads the cluster's base
		// image over the libvirt connection, which is a multi-GB transfer over an SSH tunnel when
		// KAAS_KVM_HOST is remote (KAAS_RECONCILE_JOB_TIMEOUT below exists because of exactly that -
		// see docs/deploy/providers/libvirt.md#remote-kvm-hosts). River's default job timeout would
		// otherwise cut the reconcile short mid-step - an upload just restarts from zero on retry, which
		// never converges if the timeout is shorter than the transfer takes.
		JobTimeout:           jobTimeout,
		RescueStuckJobsAfter: jobTimeout + rescueSlack,
		SoftStopTimeout:      grace,
	})
	if err != nil {
		return nil, err
	}
	return &River{client: client, pool: pool, rec: rec, interval: time.Second, log: log}, nil
}

// Start begins working jobs and launches the enqueue loop. Non-blocking.
//
// What is safe to run in EVERY worker replica and what is not:
//
//   - Job work and the enqueue loop are: uniqueness on ClusterID (across the active states) means
//     at most one job per cluster is in flight platform-wide no matter how many workers run, and a
//     duplicate insert from another replica's enqueue loop is deduped by the same constraint.
//   - The three ticker loops are NOT. They are per-process timers with nothing serializing them,
//     and GC in particular DESTROYS INFRASTRUCTURE - two replicas sweeping the same orphan would
//     run `tofu destroy` concurrently against one workspace. So they run only in the replica
//     holding the leader lease (see leaderLoop); the rest stand by, ready to take over.
func (o *River) Start(ctx context.Context) error {
	ctx, o.cancel = context.WithCancel(ctx)
	if err := o.client.Start(ctx); err != nil {
		o.cancel()
		return err
	}
	o.loops.Go(func() { o.enqueueLoop(ctx) })
	o.loops.Go(func() { o.leaderLoop(ctx) })
	o.log.Info("river reconciler started")
	return nil
}

// gcLoop runs the orphan sweep periodically. It's a plain in-process ticker (not a River
// job): GC is host-local infra reconciliation, not per-cluster durable work. Leader-only.
func (o *River) gcLoop(ctx context.Context) {
	t := time.NewTicker(gcInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.rec.GC(ctx)
		}
	}
}

// metricsLoop samples live resource-usage from Ready clusters periodically. Like gcLoop it's a
// plain in-process ticker, not a durable job: it's read-only telemetry served read-through, so a
// missed sample just means a slightly staler dashboard until the next tick.
func (o *River) metricsLoop(ctx context.Context) {
	t := time.NewTicker(metricsInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.rec.CollectMetrics(ctx)
		}
	}
}

// healthLoop evaluates each Ready cluster's health checks periodically. Like metricsLoop it's a
// plain in-process ticker, not a durable job: it's read-only telemetry served read-through, and it
// never mutates desired state, so a missed evaluation just means a slightly staler health panel.
func (o *River) healthLoop(ctx context.Context) {
	t := time.NewTicker(healthInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.rec.CheckHealth(ctx)
		}
	}
}

// Stop takes this worker out of service without stranding its work: it fetches no more jobs, sees the
// running ones finish or go back on the queue, and waits for the leader's loops, whose orphan sweep may
// be halfway through a `tofu destroy`. A no-op when Start was never called (the API process, which only
// shares the store).
func (o *River) Stop() {
	if o.cancel == nil {
		return
	}
	o.cancel()
	ctx, done := context.WithTimeout(context.Background(), stopLimit)
	defer done()
	if err := o.client.Stop(ctx); err != nil {
		o.log.Error("river: stopping with a job still running - its cluster waits until the job is rescued", "err", err)
	}
	idle := make(chan struct{})
	go func() {
		o.loops.Wait()
		close(idle)
	}()
	select {
	case <-idle:
	case <-ctx.Done():
		o.log.Error("river: stopping with a leader loop still running")
	}
}

func (o *River) enqueueLoop(ctx context.Context) {
	t := time.NewTicker(o.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.enqueueDue(ctx)
		}
	}
}

// uniqueActiveStates excludes Completed/Discarded/Cancelled so a finished job doesn't block
// enqueuing the cluster's next phase. (Available, Pending, Running, Scheduled are required.)
var uniqueActiveStates = []rivertype.JobState{
	rivertype.JobStateAvailable,
	rivertype.JobStatePending,
	rivertype.JobStateRunning,
	rivertype.JobStateRetryable,
	rivertype.JobStateScheduled,
}

func (o *River) enqueueDue(ctx context.Context) {
	clusters, err := o.rec.clustersNeedingWork()
	if err != nil {
		o.log.Error("river enqueue: list clusters", "err", err)
		return
	}
	for _, c := range clusters {
		res, err := o.client.Insert(ctx, ReconcileArgs{ClusterID: c.ID}, &river.InsertOpts{
			Queue:      river.QueueDefault,
			UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: uniqueActiveStates},
		})
		if err != nil {
			o.log.Error("river enqueue: insert", "cluster", c.ID, "err", err)
			continue
		}
		// A cluster the user asked to delete must not wait out a failing step's exponential
		// backoff. When a broken cluster hot-loops, its reconcile job is parked as `retryable`
		// minutes-to-hours in the future, and this fresh insert is deduped against it by the
		// ClusterID uniqueness - so without help the teardown wouldn't run until that backed-off
		// retry finally fires. Pull the parked job forward instead: the worker re-reads the cluster
		// and sees Phase=Deleting, so it destroys now. Delete supersedes whatever step was failing,
		// so bypassing its backoff is correct, not a hot-loop - and only the phases in expedited get
		// this, so a still-converging cluster keeps its backoff and doesn't hammer the infra every tick.
		if expedited(c.Phase) && res.UniqueSkippedAsDuplicate && jobParkedInFuture(res.Job) {
			if _, err := o.client.JobRetry(ctx, res.Job.ID); err != nil {
				o.log.Error("river enqueue: expedite", "cluster", c.ID, "phase", c.Phase, "job", res.Job.ID, "err", err)
			}
		}
	}
}

// expedited reports whether a job parked in this phase is pulled forward: a delete, for the reason
// above, and periodic maintenance. A failed attempt at that puts the cluster back to Ready and parks
// nothing (settleMaintenance), so a job found parked there comes from a version that did - by up to
// days, with every change to the cluster waiting behind it.
func expedited(p domain.Phase) bool {
	switch p {
	case domain.PhaseDeleting, domain.PhaseRenewingCerts, domain.PhaseDefragmentingEtcd, domain.PhaseSnapshottingEtcd:
		return true
	default:
		return false
	}
}

// jobParkedInFuture reports whether a job is waiting to run at a later time - a retryable job
// backed off after a failure, or one explicitly scheduled ahead - rather than already available
// or running. Only those need pulling forward: an available job will be worked on the next fetch,
// and JobRetry leaves a running job untouched.
func jobParkedInFuture(j *rivertype.JobRow) bool {
	if j == nil {
		return false
	}
	switch j.State {
	case rivertype.JobStateRetryable, rivertype.JobStateScheduled:
		return j.ScheduledAt.After(time.Now())
	default:
		return false
	}
}
