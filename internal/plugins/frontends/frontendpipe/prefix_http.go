package frontendpipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// PrefixCodec supplies only wire-owned parsing; the mount owns authority.
type PrefixCodec struct {
	KnownFields []string
	// Operation is the scope operation passed to mount.Bind. Empty retains
	// the legacy "chat.completions" operation.
	Operation string
	// HistoryField is the top-level history array field captured for reuse.
	// Empty retains the legacy "messages" field.
	HistoryField string
	// ExcludeFields names top-level fields whose presence declines prefix
	// participation entirely (cold decode, no bind or staging).
	ExcludeFields []string
	// AcquireGate decides whether a bound session attempts store Acquire.
	// Nil retains the legacy resume-token gate.
	AcquireGate func(aipapi.SessionRef) bool
	Session     func([]byte, DecodeContext) (aipapi.SessionRef, error)
	Decode      func(DecodeContext, prefixreuse.VerifiedPrefix) (*Decoded, []prefixreuse.DecodedItem, error)
}

type prefixHTTPRequest struct {
	store     *prefixreuse.Store
	candidate *prefixreuse.Candidate
	consumed  bool
	decision  prefixreuse.Decision
}
type prefixConsumptionKey struct{}

var errPrefixCold = errors.New("frontendpipe: prefix cold fallback")

func (p *prefixHTTPRequest) discard() {
	if p.store != nil {
		p.store.RecordDecision(p.decision)
	}
	if p.candidate != nil {
		p.candidate.Discard()
		p.candidate = nil
	}
}

func (p *prefixHTTPRequest) publish(ctx context.Context) {
	if p.store != nil && p.candidate != nil && p.consumed && ctx.Err() == nil {
		// Attach this turn's consumer-derived values (collected at the
		// actual invocation points under the bound request) to the one
		// decoded candidate, so decoded history and derived values publish
		// as a single entry. Attachment refusal (for example budget)
		// degrades to publishing the decoded candidate alone.
		if src, ok := prefixreuse.DerivedItemsFromContext(ctx); ok {
			for _, items := range src.DerivedItemSets() {
				p.candidate.AttachDerived(ctx, items)
			}
		}
		p.store.Publish(ctx, p.candidate)
	}
}

// NotePrefixConsumption requires successful terminal delivery and stream cleanup,
// including Close. Only legacy empty, completed and incomplete statuses permit
// publication; unknown future statuses fail closed. It never signals ingress acceptance.
func NotePrefixConsumption(ctx context.Context, status string) {
	p, _ := ctx.Value(prefixConsumptionKey{}).(*prefixHTTPRequest)
	if p != nil && ctx.Err() == nil && (status == "" || status == "completed" || status == "incomplete") {
		p.consumed = true
	}
}

func (p *prefixHTTPRequest) decode(ctx context.Context, mount httpcontract.PrefixReuseMount, codec *PrefixCodec, dctx DecodeContext, resolved routing.ResolvedRoute, capture *canonicalCapture, src *prefixDecodeSource) (context.Context, *Decoded, error) {
	p.decision = prefixreuse.DecodeUnsupported
	if capture.history != nil {
		for _, name := range codec.ExcludeFields {
			if i := slices.Index(capture.history.known, name); i >= 0 && i < len(capture.history.outer) && capture.history.outer[i].present {
				return ctx, nil, errPrefixCold
			}
		}
	}
	var metadata []byte
	for i, name := range capture.history.known {
		if name == "metadata" && capture.history.outer[i].present {
			span := capture.history.outer[i].span
			if span.Length > 64<<10 {
				return ctx, nil, errPrefixCold
			}
			var err error
			metadata, err = io.ReadAll(capture.section(ctx, span.Offset, span.Length))
			if err != nil {
				p.decision = prefixreuse.DecodeUnverifiable
				return ctx, nil, errPrefixCold
			}
		}
	}
	session, err := codec.Session(metadata, dctx)
	if err != nil {
		p.decision = prefixreuse.DecodeUnverifiable
		return ctx, nil, errPrefixCold
	}
	routeCtx := bindDecodedRoute(ctx, &Decoded{}, resolved)
	operation := codec.Operation
	if operation == "" {
		operation = "chat.completions"
	}
	bound, in, ok := mount.Bind(routeCtx, mount.Instance, operation, session, dctx.RouteSelector)
	if !ok {
		p.decision = prefixreuse.DecodeAuthority
		return ctx, nil, errPrefixCold
	}
	ctx = context.WithValue(bound, prefixConsumptionKey{}, p)
	dctx.Ctx = ctx
	var prefix prefixreuse.VerifiedPrefix
	var base *prefixreuse.VerifiedBase
	p.decision = prefixreuse.DecodeColdStart
	attempt := strings.TrimSpace(session.ResumeToken) != ""
	if codec.AcquireGate != nil {
		attempt = codec.AcquireGate(session)
	}
	// PostDecodeOnly mounts participate only after decode: acquisition,
	// verification and projection (wire decoder resume) stay unauthorized
	// exactly as strict eligibility decides, while binding above still
	// enables post-decode derived-value seeding and lookup.
	if attempt && !mount.PostDecodeOnly {
		p.decision = prefixreuse.DecodeLookupMiss
		if lease, ok := mount.Store.Acquire(ctx, in); ok {
			prefix, err = lease.Verify(ctx, in, src.view)
			if verified, ok := lease.Base(); ok {
				base = verified
				defer base.Release()
			}
			lease.Release()
			p.decision = prefixreuse.DecodeMismatch
			if err != nil {
				p.decision = prefixreuse.DecodeUnverifiable
			}
		}
	}
	dctx.history = capture.history
	if prefix.Present && len(prefix.Items) > 0 && src.project != nil {
		if body, release, ok := src.project(ctx, prefix); ok {
			projected := dctx
			projected.Body = body
			projected.history = nil
			staged := false
			defer func() {
				if !staged {
					release()
				}
			}()
			decoded, items, decodeErr := codec.Decode(projected, prefix)
			if decodeErr == nil {
				p.stage(ctx, mount, in, src.view, decoded, items, prefix, base)
				staged = true
				release()
				return ctx, decoded, nil
			}
			release()
			staged = true
			// The projection changed offsets and skipped prefix items. Replay the
			// original body through the same codec before effects to preserve its
			// exact control, suffix, omission and error precedence.
		}
	}
	body := src.body
	if body == nil {
		body, err = src.full(ctx)
		if err != nil {
			p.decision = src.fallbackDecision()
			return ctx, nil, err
		}
	}
	dctx.Body = body
	dctx.history = capture.history
	decoded, items, err := codec.Decode(dctx, prefix)
	if err != nil {
		p.decision = prefixreuse.DecodeError
		return ctx, nil, err
	}
	p.stage(ctx, mount, in, src.stageView(), decoded, items, prefix, base)
	return ctx, decoded, nil
}

func (p *prefixHTTPRequest) stage(ctx context.Context, mount httpcontract.PrefixReuseMount, in prefixreuse.ProbeInput, view prefixreuse.HistoryView, decoded *Decoded, items []prefixreuse.DecodedItem, prefix prefixreuse.VerifiedPrefix, base *prefixreuse.VerifiedBase) {
	if decoded == nil || decoded.Call == nil {
		return
	}
	p.store = mount.Store
	p.candidate = nil
	if base != nil {
		p.candidate, _ = mount.Store.StageDecodedFrom(ctx, in, view, items, base)
		// Withdraw the pin before any full-copy fallback so its prefix bytes are
		// not charged while the fallback reserves the whole history.
		base.Release()
	}
	if p.candidate == nil {
		p.candidate, _ = mount.Store.StageDecoded(ctx, in, view, items)
	}
	if prefix.Present && prefix.SourceCount == len(items) && len(prefix.Items) > 0 && len(prefix.Items) <= len(items) {
		p.decision = prefixreuse.DecodeResumed
		mount.Store.RecordVerifiedResume(len(prefix.Items))
	}
}

// prefixDecodeSource defers the exact full replay until a codec actually needs
// it. Compact projection is offered only for a spilled current capture with no
// raw tap, so codec work can start from current controls and the unmatched
// suffix while the verified prefix remains an independent heap value.
type prefixDecodeSource struct {
	view    prefixreuse.HistoryView
	body    []byte
	replay  *prefixReplay
	project func(context.Context, prefixreuse.VerifiedPrefix) ([]byte, func(), bool)
}

type prefixReplay struct {
	capture  *canonicalCapture
	retained *retainedBody
	charge   retainedBody
	payload  []byte
	loaded   bool
}

func (r *prefixReplay) load(ctx context.Context) ([]byte, error) {
	if r.loaded {
		return r.payload, nil
	}
	release, err := r.charge.reserve(ctx, r.capture.size)
	if err != nil {
		r.capture.history.fallback = prefixreuse.DecodeBudget
		return nil, errPrefixCold
	}
	r.charge.release = release
	if r.capture.size > math.MaxInt {
		r.charge.close()
		r.capture.history.fallback = prefixreuse.DecodeUnverifiable
		return nil, errPrefixCold
	}
	payload := make([]byte, int(r.capture.size))
	if _, err := io.ReadFull(r.capture.section(ctx, 0, r.capture.size), payload); err != nil {
		r.charge.close()
		r.capture.history.fallback = prefixreuse.DecodeUnverifiable
		return nil, errPrefixCold
	}
	r.payload = payload
	r.loaded = true
	return payload, nil
}

func (r *prefixReplay) commit() {
	if r == nil || !r.loaded {
		return
	}
	r.capture.tail = nil
	r.retained.close()
	r.retained.release, r.charge.release = r.charge.release, nil
}

func (r *prefixReplay) close() {
	if r == nil {
		return
	}
	r.charge.close()
	r.payload = nil
	r.loaded = false
}

func (s *prefixDecodeSource) full(ctx context.Context) ([]byte, error) {
	if s.body != nil {
		return s.body, nil
	}
	if s.replay == nil {
		return nil, errPrefixCold
	}
	return s.replay.load(ctx)
}

func (s *prefixDecodeSource) fallbackDecision() prefixreuse.Decision {
	if s.replay != nil && s.replay.capture.history != nil && s.replay.capture.history.fallback != prefixreuse.DecodeUnsupported {
		return s.replay.capture.history.fallback
	}
	return prefixreuse.DecodeUnverifiable
}

func (s *prefixDecodeSource) stageView() prefixreuse.HistoryView {
	view := s.view
	if s.replay != nil && s.replay.loaded && s.replay.payload != nil {
		view.Source = bytes.NewReader(s.replay.payload)
	}
	return view
}

// The replay reservation overlaps the original capture until verification and
// candidate staging finish. Refusal is advisory and leaves the cold decoder's
// original backing and error precedence intact. Current capture spill is not
// retained cache backing.
func decodePrefixCaptured(ctx context.Context, session *spill.Session, c *canonicalCapture, retained *retainedBody, noTap bool, decode func(*prefixDecodeSource) (*Decoded, error)) (*Decoded, []byte, bool, error) {
	if c.history != nil {
		defer c.history.close()
	}
	view, ok := c.historyView(ctx)
	if !ok {
		return nil, nil, false, nil
	}
	var cursor *captureHistoryReaderAt
	if len(c.blocks) != 0 {
		cursor = newCaptureHistoryReaderAt(ctx, c)
		view.Source = cursor
		defer func() { _ = cursor.Close() }()
	}
	var replay *prefixReplay
	if len(c.blocks) != 0 {
		replay = &prefixReplay{capture: c, retained: retained}
		replay.charge.limiter = retained.limiter
		defer replay.close()
	}
	src := &prefixDecodeSource{view: view, replay: replay}
	switch {
	case replay == nil:
		src.body = c.tail
		view.Source = bytes.NewReader(src.body)
		src.view = view
	case noTap && !c.inlineFallback:
		src.project = func(ctx context.Context, prefix prefixreuse.VerifiedPrefix) ([]byte, func(), bool) {
			return projectHistoryBody(ctx, c, retained, view, prefix)
		}
	default:
		// A raw tap or a refused fragment spill still needs the exact original
		// body. Preserve the eager replay and read it once into memory.
		payload, err := src.full(ctx)
		if err != nil {
			return nil, nil, false, nil
		}
		view.Source = bytes.NewReader(payload)
		src.view = view
	}
	decoded, err := decode(src)
	if err == errPrefixCold {
		return nil, nil, false, nil
	}
	var payload []byte
	if replay != nil {
		replay.commit()
		if replay.loaded {
			payload = replay.payload
		}
	} else {
		payload = src.body
	}
	if err == nil && decoded != nil && !c.inlineFallback {
		if e := spillDecoded(ctx, session, decoded.Call); e != errSpillFallback {
			err = e
		}
	}
	if noTap && err == nil {
		payload = nil
	}
	return decoded, payload, true, err
}
