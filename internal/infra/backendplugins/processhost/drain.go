package processhost

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// Connector diagnostic budget defaults.
//
// The drain keeps a connector's stdout and stderr readable for the whole
// process lifetime, so the host reads, copies and schedules on the
// connector's behalf for as long as it writes. The threat model requires
// bounded plugin log and diagnostic output (TM-07), so every drained byte is
// charged against a budget and a connector that outruns the budget is
// terminated instead of being allowed to keep the host busy.
const (
	// defaultOutputBurstBytes is the allowance a connector may spend at once.
	defaultOutputBurstBytes int64 = 4 << 20
	// defaultOutputBytesPerSecond is the sustained allowance.
	defaultOutputBytesPerSecond int64 = 1 << 20
	// drainChunkBytes is the read size of the drain workers.
	drainChunkBytes = 32 << 10
	// maxRefillInterval bounds the refill arithmetic so a long idle period
	// cannot overflow the token computation.
	maxRefillInterval = 10 * time.Second
)

// OutputBudget bounds the diagnostics a single connector generation may emit.
//
// The budget is a token bucket: BurstBytes is the allowance a connector may
// spend at once, and BytesPerSecond is the sustained allowance it refills at.
// A zero value selects the package default for that field.
type OutputBudget struct {
	// BurstBytes is the burst allowance in bytes.
	BurstBytes int64
	// BytesPerSecond is the sustained allowance in bytes per second.
	BytesPerSecond int64
}

// normalized returns the budget with the package defaults applied.
func (b OutputBudget) normalized() OutputBudget {
	if b.BurstBytes <= 0 {
		b.BurstBytes = defaultOutputBurstBytes
	}
	if b.BytesPerSecond <= 0 {
		b.BytesPerSecond = defaultOutputBytesPerSecond
	}
	return b
}

// outputBudget is the mutable token bucket behind OutputBudget.
type outputBudget struct {
	mu       sync.Mutex
	capacity int64
	rate     int64
	tokens   int64
	last     time.Time
	now      func() time.Time
}

func newOutputBudget(b OutputBudget, now func() time.Time) *outputBudget {
	n := b.normalized()
	if now == nil {
		now = time.Now
	}
	return &outputBudget{
		capacity: n.BurstBytes,
		rate:     n.BytesPerSecond,
		tokens:   n.BurstBytes,
		now:      now,
	}
}

// charge accounts n drained bytes and reports whether the connector outran
// its allowance. The burst allowance is spent first; the sustained allowance
// refills it over time.
func (b *outputBudget) charge(n int64) bool {
	if n <= 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if !b.last.IsZero() {
		elapsed := min(now.Sub(b.last), maxRefillInterval)
		if elapsed > 0 {
			b.tokens += int64(elapsed) * b.rate / int64(time.Second)
			if b.tokens > b.capacity {
				b.tokens = b.capacity
			}
		}
	}
	b.last = now
	b.tokens -= n
	return b.tokens < 0
}

// pipeDrain owns the goroutines that consume a launched connector's stdout and
// stderr for the whole process lifetime.
//
// A connector reports progress and diagnostics on stderr. When nobody reads
// that pipe, the OS pipe buffer fills (64 KiB on Linux) and the connector's
// next write blocks forever: the connector stalls mid-request, possibly while
// holding a turn claim, and the host is still waiting for the peer to
// authenticate. The host therefore drains both pipes and discards the bytes.
//
// The drained bytes stay off every surface: they are not forwarded to a
// client, and they are not forwarded to the operator log (see
// docs/backend-plugins/threat-model.md, TM-07). Nothing is buffered, so the
// drain has a constant memory footprint, and every byte is charged against
// the diagnostic budget so a flooding connector is stopped rather than
// served.
type pipeDrain struct {
	stdout io.ReadCloser
	stderr io.ReadCloser

	budget    *outputBudget
	failure   atomic.Pointer[error]
	onFailure func(error)

	wg        sync.WaitGroup
	remaining atomic.Int32
	done      chan struct{}
	once      sync.Once
	stopErr   error
}

// startPipeDrain begins draining the process pipes under the diagnostic
// budget. onFailure runs once for the first terminal drain failure.
func startPipeDrain(proc Process, budget OutputBudget, onFailure func(error)) *pipeDrain {
	if proc == nil {
		return nil
	}
	d := &pipeDrain{
		stdout:    proc.Stdout(),
		stderr:    proc.Stderr(),
		budget:    newOutputBudget(budget, nil),
		onFailure: onFailure,
		done:      make(chan struct{}),
	}
	d.wg.Add(2)
	d.remaining.Store(2)
	go d.consume(&d.stdout)
	go d.consume(&d.stderr)
	return d
}

// consume copies one pipe into the discard sink until the pipe ends, fails, or
// is closed by the owner. The drain keeps reading after a budget breach: the
// owner terminates the connector, and stopping the read here would recreate
// the blocked write this drain exists to prevent.
func (d *pipeDrain) consume(pipe *io.ReadCloser) {
	defer func() {
		// done closes once both readers returned, which is the drain's own
		// completion signal; teardown never joins a single reader.
		if d.remaining.Add(-1) == 0 {
			close(d.done)
		}
	}()
	defer d.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			d.reportFailure(safety.Capture(safety.BoundaryWorker, "read_connector_pipe", r))
		}
	}()
	if *pipe == nil {
		return
	}
	buf := make([]byte, drainChunkBytes)
	for {
		n, err := (*pipe).Read(buf)
		if n > 0 && d.budget.charge(int64(n)) {
			d.reportFailure(ReasonConnectorOutputLimitExceeded)
		}
		if err != nil {
			return
		}
	}
}

// reportFailure records the cause before notifying the owner. Notification
// runs separately because teardown joins the worker that detected the failure.
func (d *pipeDrain) reportFailure(err error) {
	if d.failure.CompareAndSwap(nil, &err) && d.onFailure != nil {
		go d.onFailure(err)
	}
}

func (d *pipeDrain) terminalError() error {
	if d != nil {
		if failure := d.failure.Load(); failure != nil {
			return *failure
		}
	}
	return nil
}

func (d *pipeDrain) closePipes() error {
	if d == nil {
		return nil
	}
	d.once.Do(func() {
		// A panicking Close must not leave the other pipe unclosed.
		if d.stdout != nil {
			d.stopErr = closeConnectorPipe("close_connector_stdout", d.stdout)
		}
		if d.stderr != nil {
			d.stopErr = errors.Join(d.stopErr, closeConnectorPipe("close_connector_stderr", d.stderr))
		}
	})
	return d.stopErr
}

var (
	// errPipeDrainIncomplete reports a bounded teardown that could not confirm
	// the diagnostic readers had finished.
	errPipeDrainIncomplete = errors.New("connector teardown incomplete: diagnostic drain still active")
	// errConnectorReapIncomplete reports a bounded teardown that could not
	// confirm the connector process was collected.
	errConnectorReapIncomplete = errors.New("connector teardown incomplete: process reap unconfirmed")
)

// connectorTeardownBound is how long a teardown caller waits for one physical
// retirement step before reporting it as unconfirmed. It bounds the caller, not
// the teardown: the generation keeps ownership until the step really finishes.
const connectorTeardownBound = time.Second

// retire performs the single physical retirement attempt for a generation's
// process and diagnostic drain, and reports a bounded result.
//
// The attempt always runs in one goroutine so a non-cooperative process cannot
// block the caller, a duplicate caller, or Host.Close. complete runs only after
// the process reap and the drain both finished, so a partial result never
// releases the generation's ownership. reaping happens before or after joining
// the readers depending on whether the pipe Close succeeded: a failed Close may
// leave a reader blocked on a handle only the process owner can release.
func (d *pipeDrain) retire(proc Process, reapAfterJoin bool, complete func()) error {
	timeout := time.NewTimer(connectorTeardownBound)
	defer timeout.Stop()
	reaped := make(chan error, 1)
	retired := make(chan struct{})
	go func() {
		if reapAfterJoin && d != nil {
			join := time.NewTimer(connectorTeardownBound)
			defer join.Stop()
			select {
			case <-d.done:
			case <-join.C:
				// Readers ignored a successful Close. Reap anyway: the
				// process owns the descriptors they may be blocked on.
			}
		}
		err := reapProcess(proc)
		reaped <- err
		if err != nil {
			return
		}
		if d != nil {
			<-d.done
		}
		complete()
		close(retired)
	}()
	var reapErr error
	select {
	case reapErr = <-reaped:
	case <-timeout.C:
		return errConnectorReapIncomplete
	}
	if reapErr != nil {
		return reapErr
	}
	select {
	case <-retired:
		return nil
	case <-timeout.C:
		return errPipeDrainIncomplete
	}
}

func closeConnectorPipe(operation string, pipe io.ReadCloser) error {
	if pipe == nil {
		return nil
	}
	return safety.Call(safety.BoundaryWorker, operation, func() error {
		_ = pipe.Close()
		return nil
	})
}
