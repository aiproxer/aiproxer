package runtimebundle

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/agentfacts"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/liveinventory"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

var errVisibilityWire = errors.New("visibility: invalid snapshot")

type visibilityWireValue struct {
	Value       leglifecycle.ObservationValue
	RemainingMS int64
}

type visibilityWire struct {
	Version   int
	Source    string
	Truncated bool
	Unknown   bool
	Values    []visibilityWireValue
}

func encodeVisibility(ctx context.Context, source leglifecycle.VisibilitySource, owner string, captureStart time.Time) ([]byte, error) {
	wire := visibilityWire{Version: 1, Source: owner, Truncated: source.Truncated, Unknown: source.ActivityUnknown, Values: []visibilityWireValue{}}
	for _, v := range source.Observations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := time.Duration(0)
		if !v.EndedAt.IsZero() {
			remaining = v.ExpiresAt.Sub(source.CapturedAt) - time.Since(captureStart) - liveinventory.WorkBudget
			if remaining <= 0 {
				continue
			}
		}
		v.ExpiresAt = time.Time{}
		wire.Values = append(wire.Values, visibilityWireValue{v, remaining.Milliseconds()})
	}
	// Encode each value once; the bounded prefix never marshals a large page repeatedly.
	var out bytes.Buffer
	header, err := jsoncodec.Marshal(struct {
		Version   int
		Source    string
		Truncated bool
		Unknown   bool
	}{wire.Version, wire.Source, wire.Truncated, wire.Unknown})
	if err != nil {
		return nil, err
	}
	out.Write(header[:len(header)-1])
	out.WriteString(",\"Values\":[")
	for i, v := range wire.Values {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		b, err := jsoncodec.Marshal(v)
		if err != nil {
			return nil, err
		}
		if i >= 1024 || len(b) > 4352 || out.Len()+len(b)+3 > liveinventory.MaxPayload {
			return nil, errVisibilityWire
		}
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(b)
	}
	out.WriteString("]}")
	return out.Bytes(), nil
}

// Whole-source wire limits bound every count and size in a single incremental
// scanner pass before the one typed decode allocates any observation. The
// token budget preserves the prior per-value 512-token policy across 1024
// observations plus envelope slack; BLegs fan-out stays 16 via the bounder.
var visibilityWireLimits = jsonshape.Limits{
	MaxBytes:             liveinventory.MaxPayload,
	MaxDepth:             8,
	MaxTokens:            1024*512 + 4096,
	MaxArrayElems:        1024,
	MaxObjectKeys:        32,
	MaxKeyBytes:          64,
	MaxStringBytes:       512,
	MaxNumberBytes:       32,
	RejectDuplicateNames: true,
}

const (
	visibilityMaxObservations = 1024
	visibilityMaxCandidates   = 16
	visibilityMaxElementBytes = 4352
	visibilityMaxValueBytes   = 4096
)

// visibilityWireBounder is a small event handler around the existing
// incremental scanner. It rejects structural excess (unknown members,
// observation/candidate over-count, oversize elements) during the scan, so
// the single typed decode that follows only allocates an already-bounded
// shape. Scalar content policy (control characters, agent families,
// knownness) stays in safeVisibilityValue; metadata identity stays with the
// typed decode below.
type visibilityWireBounder struct {
	frames   []visibilityWireFrame
	rootKeys map[string]bool
}

type visibilityWireFrame struct {
	object bool
	key    string
	depth  int
	count  int
}

func (b *visibilityWireBounder) OnEvent(e jsonshape.Event) error {
	switch e.Type {
	case jsonshape.EventKey:
		return nil
	case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
		return b.push(e)
	case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
		return b.pop(e)
	default:
		return b.scalar(e)
	}
}

func (b *visibilityWireBounder) push(e jsonshape.Event) error {
	isObject := e.Type == jsonshape.EventObjectStart
	parent := -1
	if n := len(b.frames); n > 0 {
		parent = n - 1
	}
	parentIsObject := parent < 0 || b.frames[parent].object
	switch e.Depth {
	case 1:
		if !isObject || e.Key != "" || parent >= 0 {
			return errVisibilityWire
		}
	case 2:
		if parent < 0 || b.frames[parent].depth != 1 || !parentIsObject || e.Key != "Values" || isObject {
			return errVisibilityWire
		}
		b.rootKeys[e.Key] = true
	case 3:
		if parent < 0 || b.frames[parent].object || b.frames[parent].depth != 2 {
			return errVisibilityWire
		}
		if !isObject {
			return errVisibilityWire
		}
		b.frames[parent].count++
		if b.frames[parent].count > visibilityMaxObservations {
			return errVisibilityWire
		}
	case 4:
		if parent < 0 || !b.frames[parent].object || b.frames[parent].depth != 3 {
			return errVisibilityWire
		}
		if e.Key != "Value" || !isObject {
			return errVisibilityWire
		}
	case 5:
		if parent < 0 || !b.frames[parent].object || b.frames[parent].depth != 4 || b.frames[parent].key != "Value" {
			return errVisibilityWire
		}
		if e.Key != "Call" || !isObject {
			return errVisibilityWire
		}
	case 6:
		if parent < 0 || !b.frames[parent].object || b.frames[parent].depth != 5 || b.frames[parent].key != "Call" {
			return errVisibilityWire
		}
		if e.Key != "BLegs" || isObject {
			return errVisibilityWire
		}
	case 7:
		if parent < 0 || b.frames[parent].object || b.frames[parent].depth != 6 {
			return errVisibilityWire
		}
		if !isObject {
			return errVisibilityWire
		}
		b.frames[parent].count++
		if b.frames[parent].count > visibilityMaxCandidates {
			return errVisibilityWire
		}
	default:
		return errVisibilityWire
	}
	b.frames = append(b.frames, visibilityWireFrame{object: isObject, key: e.Key, depth: e.Depth})
	return nil
}

func (b *visibilityWireBounder) pop(e jsonshape.Event) error {
	n := len(b.frames)
	if n == 0 {
		return errVisibilityWire
	}
	// End events carry the depth of the previously scanned token, not the
	// closing container, so match by stack top and use the recorded depth.
	frame := b.frames[n-1]
	if frame.object != (e.Type == jsonshape.EventObjectEnd) {
		return errVisibilityWire
	}
	b.frames = b.frames[:n-1]
	switch frame.depth {
	case 1:
		for _, k := range []string{"Version", "Source", "Truncated", "Unknown", "Values"} {
			if !b.rootKeys[k] {
				return errVisibilityWire
			}
		}
	case 3:
		if e.Span.Length > visibilityMaxElementBytes {
			return errVisibilityWire
		}
	case 4:
		if frame.key == "Value" && e.Span.Length > visibilityMaxValueBytes {
			return errVisibilityWire
		}
	}
	return nil
}

func visibilityWireBool(t jsonshape.EventType) bool {
	return t == jsonshape.EventTrue || t == jsonshape.EventFalse
}

func (b *visibilityWireBounder) scalar(e jsonshape.Event) error {
	switch e.Depth {
	case 2:
		b.rootKeys[e.Key] = true
		switch e.Key {
		case "Version":
			if e.Type != jsonshape.EventNumber {
				return errVisibilityWire
			}
		case "Source":
			if e.Type != jsonshape.EventString {
				return errVisibilityWire
			}
		case "Truncated", "Unknown":
			if !visibilityWireBool(e.Type) {
				return errVisibilityWire
			}
		default:
			return errVisibilityWire
		}
	case 4:
		if e.Key != "RemainingMS" || e.Type != jsonshape.EventNumber {
			return errVisibilityWire
		}
	case 5:
		switch e.Key {
		case "ID":
			if e.Type != jsonshape.EventNumber {
				return errVisibilityWire
			}
		case "EndedAt", "ExpiresAt", "State":
			if e.Type != jsonshape.EventString {
				return errVisibilityWire
			}
		case "Truncated", "Redacted", "ScopeRedacted":
			if !visibilityWireBool(e.Type) {
				return errVisibilityWire
			}
		default:
			return errVisibilityWire
		}
	case 6:
		// The encoder emits a nil leg set as null; the typed decode keeps it nil.
		if e.Key == "BLegs" && e.Type == jsonshape.EventNull {
			return nil
		}
		switch e.Key {
		case "StartedAt", "Frontend", "Agent", "ClientIP", "Principal", "Credential", "Tenant", "Department", "ALegID":
			if e.Type != jsonshape.EventString {
				return errVisibilityWire
			}
		case "TenantKnown", "DepartmentKnown":
			if !visibilityWireBool(e.Type) {
				return errVisibilityWire
			}
		default:
			return errVisibilityWire
		}
	case 8:
		switch e.Key {
		case "ID", "Backend", "Model", "State":
			if e.Type != jsonshape.EventString {
				return errVisibilityWire
			}
		default:
			return errVisibilityWire
		}
	default:
		return errVisibilityWire
	}
	return nil
}

func preflightVisibilityWire(ctx context.Context, raw []byte) error {
	b := &visibilityWireBounder{rootKeys: make(map[string]bool, 5)}
	scanner := jsonshape.NewPreflightScanner(ctx, visibilityWireLimits, jsonshape.WithEventHandler(b))
	if _, err := scanner.ScanBuffered(raw, 32<<10, true); err != nil {
		return err
	}
	return nil
}

func safeVisibilityValue(v leglifecycle.ObservationValue) bool {
	if v.ID == 0 || v.Call.StartedAt.IsZero() || !v.ExpiresAt.IsZero() || len(v.Call.BLegs) > 16 {
		return false
	}
	if v.State != "ended" && v.State != "bridged" && v.State != "unbridged" {
		return false
	}
	if (v.State == "ended") != (!v.EndedAt.IsZero()) {
		return false
	}
	f := v.Call.LiveFacts
	strings := []string{v.Call.ALegID, f.Frontend, f.Agent, f.ClientIP, f.Principal, f.Credential, f.Tenant, f.Department}
	for _, b := range v.Call.BLegs {
		if b.State != "bridged" && b.State != "launching" && b.State != "opened" {
			return false
		}
		strings = append(strings, b.ID, b.Backend, b.Model)
	}
	for _, s := range strings {
		if len(s) > 512 || !utf8.ValidString(s) {
			return false
		}
		for _, r := range s {
			if unicode.IsControl(r) {
				return false
			}
		}
	}
	switch agentfacts.Family(f.Agent) {
	case agentfacts.FamilyCodex, agentfacts.FamilyRoo, agentfacts.FamilyOpenCode, agentfacts.FamilyPi, agentfacts.FamilyDroid, agentfacts.FamilyHermes, agentfacts.Family("unknown"):
	default:
		return false
	}
	return true
}

func validVisibilitySource(s liveinventory.Source) bool {
	owner, err := hex.DecodeString(s.Incarnation)
	return err == nil && len(owner) == 16 && strings.ToLower(s.Incarnation) == s.Incarnation && s.Revision > 0 && s.Slot >= 1 && s.Slot <= liveinventory.MaxSlots && s.Age >= 0 && s.Age <= liveinventory.MetadataFor && s.Remaining >= 0 && s.Remaining <= liveinventory.LeaseFor && len(s.Payload) <= liveinventory.MaxPayload
}

func decodeVisibility(ctx context.Context, source liveinventory.Source, readStart time.Time) (leglifecycle.VisibilitySource, error) {
	result := leglifecycle.VisibilitySource{ID: source.Incarnation, Revision: uint64(source.Revision), Age: source.Age, Status: source.Status, CapturedAt: readStart}
	if len(source.Payload) == 0 || len(source.Payload) > liveinventory.MaxPayload || source.FormatVersion != 1 || source.Revision <= 0 {
		return result, errVisibilityWire
	}
	// One incremental scan bounds every count and size before the typed
	// decode below allocates any observation; unknown members, duplicate
	// shadow keys, over-count and oversize elements never reach the decoder.
	if err := preflightVisibilityWire(ctx, source.Payload); err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errVisibilityWire
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// Exactly one typed decode; DisallowUnknownFields keeps the strict
	// metadata-identity and unknown-field policy the scan cannot verify.
	dec := jsoncodec.NewDecoder(bytes.NewReader(source.Payload))
	dec.DisallowUnknownFields()
	var wire visibilityWire
	if err := dec.Decode(&wire); err != nil {
		return result, errVisibilityWire
	}
	if _, err := dec.Token(); err != io.EOF {
		return result, errVisibilityWire
	}
	if wire.Version != 1 || wire.Source != source.Incarnation || len(wire.Values) > visibilityMaxObservations {
		return result, errVisibilityWire
	}
	result.Truncated = wire.Truncated
	result.ActivityUnknown = wire.Unknown
	ids := make(map[uint64]bool, len(wire.Values))
	for _, v := range wire.Values {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if !safeVisibilityValue(v.Value) || ids[v.Value.ID] {
			return result, errVisibilityWire
		}
		ids[v.Value.ID] = true
		if v.Value.EndedAt.IsZero() {
			if v.RemainingMS != 0 {
				return result, errVisibilityWire
			}
		} else {
			if v.RemainingMS <= 0 || v.RemainingMS > int64((10*time.Minute)/time.Millisecond) {
				return result, errVisibilityWire
			}
			v.Value.ExpiresAt = readStart.Add(time.Duration(v.RemainingMS)*time.Millisecond - source.Age)
		}
		result.Observations = append(result.Observations, v.Value)
	}
	return result, nil
}
