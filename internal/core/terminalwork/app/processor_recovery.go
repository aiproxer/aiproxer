package app

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

func (p *Processor) finishTerminal(ctx context.Context, rec terminalwork.WorkRecord, state sdk.WorkState, err error) error {
	kind, provider := string(rec.Kind), strings.TrimSpace(rec.ProviderID)
	if err != nil || state == sdk.WorkStateQuarantined {
		p.observeTransition(ctx, TransitionValidationFailed, kind, provider)
	}
	if err == nil {
		p.observeTransition(ctx, string(state), kind, provider)
		return p.notifyTerminalDone(rec)
	}
	if processorPanic(err) != nil || errors.Is(err, sdk.ErrConflict) {
		p.trackTerminalCheck(rec.WorkID)
	}
	return err
}

const (
	terminalChecksPerPoll = 16
	terminalCheckInterval = time.Second
)

type terminalCheck struct {
	workID string
	next   time.Time
}

type terminalCheckQueue struct {
	mu   sync.Mutex
	fifo list.List
	byID map[string]*list.Element
}

func (q *terminalCheckQueue) add(workID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.byID == nil {
		q.byID = make(map[string]*list.Element)
	}
	if q.byID[workID] == nil {
		q.byID[workID] = q.fifo.PushBack(terminalCheck{workID: workID})
	}
}

func (q *terminalCheckQueue) remove(workID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if item := q.byID[workID]; item != nil {
		q.fifo.Remove(item)
		delete(q.byID, workID)
	}
}

func (q *terminalCheckQueue) takeDue(now time.Time) (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	item := q.fifo.Front()
	if item == nil {
		return "", false
	}
	check, ok := item.Value.(terminalCheck)
	if !ok || now.Before(check.next) {
		return "", false
	}
	// Rotate before I/O so a slow lookup cannot starve the rest of the queue.
	check.next = now.Add(terminalCheckInterval)
	item.Value = check
	q.fifo.MoveToBack(item)
	return check.workID, true
}

func (p *Processor) trackTerminalCheck(workID string) {
	_, hasLookup := p.store.(IntentLookup)
	_, hasQuery := p.store.(QueryStore)
	if hasLookup || hasQuery {
		p.terminalChecks.add(workID)
	}
}

func (p *Processor) reconcileTerminalChecks(ctx context.Context, now time.Time) error {
	// All claimed workers have returned their permits before readback starts.
	ctx, cancel := context.WithTimeout(ctx, min(p.cfg.ClaimTTL, defaultAmbiguousOpLimit))
	defer cancel()
	var joined error
	for i := 0; i < terminalChecksPerPoll && ctx.Err() == nil; i++ {
		id, ok := p.terminalChecks.takeDue(now)
		if !ok {
			break
		}
		if err := p.reconcileTerminalCheck(ctx, id); err != nil {
			joined = joinProcessorErrors(joined, &workItemError{error: err, workID: id})
		}
	}
	return joined
}

func (p *Processor) reconcileTerminalCheck(ctx context.Context, workID string) error {
	rec, err := safety.CallValue(safety.BoundaryWorker, "terminal_work_readback", func() (terminalwork.WorkRecord, error) {
		return p.readBack(ctx, workID)
	})
	if err != nil {
		return err
	}
	if rec.State == sdk.WorkStateCompleted || rec.State == sdk.WorkStateQuarantined {
		p.observeTransition(ctx, string(rec.State), string(rec.Kind), strings.TrimSpace(rec.ProviderID))
		return p.notifyTerminalDone(rec)
	}
	return nil
}

func (p *Processor) readBack(ctx context.Context, workID string) (terminalwork.WorkRecord, error) {
	if store, ok := p.store.(IntentLookup); ok {
		rec, found, err := store.LookupIntent(ctx, workID)
		if err != nil {
			return terminalwork.WorkRecord{}, err
		}
		if found && rec.WorkID == workID {
			return rec, nil
		}
	} else if store, ok := p.store.(QueryStore); ok {
		page, err := store.List(ctx, terminalwork.ListQuery{WorkID: workID, Limit: 1})
		if err != nil {
			return terminalwork.WorkRecord{}, err
		}
		if len(page.Records) == 1 && page.Records[0].WorkID == workID {
			return page.Records[0], nil
		}
	}
	return terminalwork.WorkRecord{}, errors.New("terminal work: terminal write outcome not confirmed")
}

func joinProcessorErrors(a, b error) error {
	if b == nil {
		return a
	}
	if a == nil {
		return b
	}
	return errors.Join(a, b)
}

func processorPanic(err error) error {
	var isolated *safety.PanicError
	if errors.As(err, &isolated) && isolated != nil {
		return isolated
	}
	return nil
}

func cancellationOnly(err, cause error) bool {
	if cause == nil {
		return false
	}
	switch err := err.(type) {
	case interface{ Unwrap() []error }:
		children := err.Unwrap()
		for _, child := range children {
			if !cancellationOnly(child, cause) {
				return false
			}
		}
		return len(children) > 0
	case interface{ Unwrap() error }:
		return cancellationOnly(err.Unwrap(), cause)
	default:
		return errors.Is(err, cause)
	}
}

type workItemError struct {
	error
	workID string
}

func (e *workItemError) Unwrap() error { return e.error }

func workIDLogAttr(workID string) slog.Attr {
	// Intent IDs are already derived from a digest. Hash IDs of unknown origin.
	if digest, ok := strings.CutPrefix(workID, "tw_"); ok && len(digest) == 32 {
		if _, err := hex.DecodeString(digest); err == nil {
			return slog.String("work_id", workID)
		}
	}
	sum := sha256.Sum256([]byte(workID))
	return slog.String("work_id_hash", hex.EncodeToString(sum[:16]))
}

func reportProcessorFailure(ctx context.Context, message string, err error) {
	if err == nil {
		return
	}
	// Logging is optional; even a failing logger cannot stop recovery.
	_ = safety.Call(safety.BoundaryWorker, "terminal_work_report_failure", func() error {
		if !logProcessorFailures(ctx, message, err, "") {
			slog.ErrorContext(ctx, message)
		}
		return nil
	})
}

func logProcessorFailures(ctx context.Context, message string, err error, workID string) bool {
	var attrs []slog.Attr
	switch err := err.(type) {
	case *safety.PanicError:
		if err == nil {
			return false
		}
		attrs = safety.PanicSlogFieldAttrs(err)
	case *workItemError:
		return logProcessorFailures(ctx, message, err.Unwrap(), err.workID)
	case interface{ Unwrap() []error }:
		logged := false
		for _, child := range err.Unwrap() {
			if logProcessorFailures(ctx, message, child, workID) {
				logged = true
			}
		}
		return logged
	case interface{ Unwrap() error }:
		return logProcessorFailures(ctx, message, err.Unwrap(), workID)
	default:
		if err != ErrClaimRenewFailed {
			return false
		}
		attrs = []slog.Attr{slog.String("code", errorCode(err))}
	}
	if workID != "" {
		attrs = append(attrs, workIDLogAttr(workID))
	}
	slog.LogAttrs(ctx, slog.LevelError, message, attrs...)
	return true
}
