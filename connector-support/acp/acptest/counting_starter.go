// Package acptest holds test-support helpers shared by the ACP connector
// modules. It is imported only by tests.
package acptest

import (
	"sync"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/connector-support/acp"
)

// CountingStarter wraps any [acp.ProcessStarter] and tracks how many
// processes were started and how many remain live (started but not yet
// waited on), so connector tests can assert pool bounds behaviorally: after
// any number of distinct sessions, Live must stay within the pool bound,
// and a turn for a previously seen session must not start another process.
type CountingStarter struct {
	// Inner is the starter being counted. When nil, a zero
	// [acp.ScriptedStarter] is used.
	Inner acp.ProcessStarter

	starts atomic.Int32
	live   atomic.Int32
}

func (s *CountingStarter) Start(args []string, dir string, env []string) (acp.Process, error) {
	inner := s.Inner
	if inner == nil {
		inner = &acp.ScriptedStarter{}
	}
	p, err := inner.Start(args, dir, env)
	if err != nil {
		return nil, err
	}
	s.starts.Add(1)
	s.live.Add(1)
	return &countedProcess{Process: p, live: &s.live}, nil
}

// Starts reports the total number of processes started so far.
func (s *CountingStarter) Starts() int32 { return s.starts.Load() }

// Live reports the number of started processes not yet waited on.
func (s *CountingStarter) Live() int32 { return s.live.Load() }

type countedProcess struct {
	acp.Process
	live *atomic.Int32
	done sync.Once
}

func (p *countedProcess) Wait() error {
	err := p.Process.Wait()
	p.done.Do(func() { p.live.Add(-1) })
	return err
}
