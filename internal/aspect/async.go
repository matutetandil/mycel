package aspect

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/metrics"
)

// An aspect that runs after the flow — after, on_error, on_drop — only ever
// produces side effects: its failures are logged and never change the answer.
// Its latency did, though. Run in the request goroutine, a slow or unreachable
// connector behind an audit insert made every matched request wait for it, up
// to the connector's own timeout, and an outage of a database the flow does not
// depend on turned into slow responses on that flow.
//
// `async = true` takes the aspect off the request path. The work is captured
// when the flow finishes and handed to a small pool that belongs to the aspect,
// so a stuck destination behind one aspect cannot hold back another. The pool
// is bounded both ways: a fixed number of workers, and a fixed queue in front
// of them. When the queue is full the event is dropped — logged and counted —
// rather than making the request wait, because waiting is the thing async
// exists to avoid.

const (
	// DefaultAsyncTimeout bounds one run of an async aspect when it names no
	// timeout of its own. The request's deadline no longer applies once the
	// response is written, so without one a hung connector would keep its
	// worker for ever.
	DefaultAsyncTimeout = 5 * time.Second

	// asyncWorkers is how many runs of one aspect may be in flight at once.
	asyncWorkers = 16

	// asyncQueue is how many runs of one aspect may wait for a worker.
	asyncQueue = 1024
)

// asyncJob is one run of an async aspect, with everything it reads already
// copied out of the request.
type asyncJob struct {
	ctx context.Context
	run func(ctx context.Context) error
}

// asyncPool runs the async aspects of one executor.
type asyncPool struct {
	mu      sync.Mutex
	closed  bool
	queues  map[string]chan asyncJob
	pending sync.WaitGroup // queued or running jobs
	workers sync.WaitGroup

	// stop aborts runs still going when a drain runs out of time.
	stopCtx context.Context
	stop    context.CancelFunc

	workersPerAspect int
	queueSize        int
}

func newAsyncPool() *asyncPool {
	stopCtx, stop := context.WithCancel(context.Background())
	return &asyncPool{
		queues:           make(map[string]chan asyncJob),
		stopCtx:          stopCtx,
		stop:             stop,
		workersPerAspect: asyncWorkers,
		queueSize:        asyncQueue,
	}
}

// submit queues one run of the named aspect. It never blocks: a full queue, or
// a pool that is draining, drops the run and says so.
func (p *asyncPool) submit(asp *Config, flowName string, ctx context.Context, run func(context.Context) error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.dropped(asp, flowName, "the service is shutting down or reloading")
		return
	}
	queue, ok := p.queues[asp.Name]
	if !ok {
		queue = make(chan asyncJob, p.queueSize)
		p.queues[asp.Name] = queue
		for i := 0; i < p.workersPerAspect; i++ {
			p.workers.Add(1)
			go p.work(asp, queue)
		}
	}

	timeout := asp.asyncTimeout()
	// The request's context is cancelled once the response is written, so the
	// run keeps its values (trace, logger) and none of its cancellation, and
	// gets a deadline of its own. The deadline starts when a worker picks the
	// run up: time spent queued is not time the destination had.
	job := asyncJob{ctx: context.WithoutCancel(ctx), run: func(base context.Context) error {
		runCtx, cancel := context.WithTimeout(base, timeout)
		defer cancel()
		return run(runCtx)
	}}

	p.pending.Add(1)
	select {
	case queue <- job:
		p.mu.Unlock()
	default:
		p.pending.Done()
		p.mu.Unlock()
		p.dropped(asp, flowName, "the aspect's queue is full")
	}
}

func (p *asyncPool) dropped(asp *Config, flowName, why string) {
	slog.Warn("async aspect dropped",
		"aspect", asp.Name,
		"flow", flowName,
		"reason", why)
	metrics.Default().RecordAspectAsyncDropped(asp.Name)
}

func (p *asyncPool) work(asp *Config, queue chan asyncJob) {
	defer p.workers.Done()
	for job := range queue {
		p.runOne(asp, job)
	}
}

func (p *asyncPool) runOne(asp *Config, job asyncJob) {
	defer p.pending.Done()

	// A drain that ran out of time cancels what is still going, so the
	// connectors underneath can be closed without a run still writing to them.
	ctx, cancel := context.WithCancel(job.ctx)
	defer cancel()
	go func() {
		select {
		case <-p.stopCtx.Done():
			cancel()
		case <-ctx.Done():
		}
	}()

	started := time.Now()
	status := "success"
	func() {
		// A side effect must not take the service down with it.
		defer func() {
			if r := recover(); r != nil {
				status = "error"
				slog.Error("async aspect panicked", "aspect", asp.Name, "panic", r)
			}
		}()
		if err := job.run(ctx); err != nil {
			status = "error"
		}
	}()
	metrics.Default().RecordAspectAsyncRun(asp.Name, status, time.Since(started))
}

// drain stops taking new runs and waits for the queued and running ones to
// finish, or for ctx to end, whichever is first. What has not finished by then
// is cancelled. Either way the workers are gone when it returns, so a reload
// leaves no goroutines of the configuration it replaced.
func (p *asyncPool) drain(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	for _, queue := range p.queues {
		close(queue)
	}
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.pending.Wait()
		close(done)
	}()

	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = ctx.Err()
		p.stop()
	}
	// Workers leave once their queue is empty; with stop called, every run
	// still going returns promptly, and the queued ones run cancelled.
	p.workers.Wait()
	p.stop()
	return err
}

// asyncTimeout is how long one run of this aspect may take.
func (c *Config) asyncTimeout() time.Duration {
	if c.Timeout == "" {
		return DefaultAsyncTimeout
	}
	d, err := time.ParseDuration(c.Timeout)
	if err != nil || d <= 0 {
		return DefaultAsyncTimeout
	}
	return d
}

// snapshotInput copies what an async run reads, so it does not share maps and
// slices with a request that carries on — later aspects add response fields to
// the same rows, and a connector shapes the result it returns.
func snapshotInput(input map[string]interface{}) map[string]interface{} {
	copied, _ := deepCopy(input).(map[string]interface{})
	return copied
}

func snapshotResult(result *connector.Result) *connector.Result {
	if result == nil {
		return nil
	}
	out := &connector.Result{
		Affected: result.Affected,
		LastID:   deepCopy(result.LastID),
	}
	if result.Rows != nil {
		out.Rows = make([]map[string]interface{}, len(result.Rows))
		for i, row := range result.Rows {
			out.Rows[i], _ = deepCopy(row).(map[string]interface{})
		}
	}
	if result.Metadata != nil {
		out.Metadata, _ = deepCopy(result.Metadata).(map[string]interface{})
	}
	return out
}

// deepCopy copies the containers a flow's data is made of. Anything else is a
// value, or a type nothing downstream mutates, and is shared as it is.
func deepCopy(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		if t == nil {
			return t
		}
		out := make(map[string]interface{}, len(t))
		for k, val := range t {
			out[k] = deepCopy(val)
		}
		return out
	case []interface{}:
		if t == nil {
			return t
		}
		out := make([]interface{}, len(t))
		for i, val := range t {
			out[i] = deepCopy(val)
		}
		return out
	case []map[string]interface{}:
		if t == nil {
			return t
		}
		out := make([]map[string]interface{}, len(t))
		for i, val := range t {
			out[i], _ = deepCopy(val).(map[string]interface{})
		}
		return out
	case map[string]string:
		if t == nil {
			return t
		}
		out := make(map[string]string, len(t))
		for k, val := range t {
			out[k] = val
		}
		return out
	default:
		return v
	}
}
