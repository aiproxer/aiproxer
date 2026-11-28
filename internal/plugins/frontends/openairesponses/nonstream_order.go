package openairesponses

import (
	"context"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type nonstreamOrderKind byte

const (
	nonstreamOrderMessage nonstreamOrderKind = iota
	nonstreamOrderReasoning
	nonstreamOrderExactReasoning
	nonstreamOrderTool
)

type nonstreamOrderMarker struct {
	kind         nonstreamOrderKind
	exactOrdinal int
	toolCallID   string
	customItemID string
	text         *strings.Builder
	media        []aipapi.Part
}

type nonstreamOutputOrder struct {
	markers    []nonstreamOrderMarker
	exactCount int
	seenTools  map[string]struct{}
}

func outputRunID(base string, run int) string {
	if run == 0 {
		return base
	}
	return base + "_" + strconv.Itoa(run)
}

func (o *nonstreamOutputOrder) run(kind nonstreamOrderKind) *nonstreamOrderMarker {
	i := len(o.markers) - 1
	if i < 0 || o.markers[i].kind != kind {
		o.markers = append(o.markers, nonstreamOrderMarker{kind: kind, text: new(strings.Builder)})
		i++
	}
	return &o.markers[i]
}

func (o *nonstreamOutputOrder) observe(ev aipapi.Event) {
	switch ev.Kind {
	case aipapi.EventTextDelta:
		o.run(nonstreamOrderMessage).text.WriteString(ev.Delta)
	case aipapi.EventReasoningDelta:
		o.run(nonstreamOrderReasoning).text.WriteString(ev.Delta)
	case aipapi.EventAssistantImageRef, aipapi.EventAssistantFileRef:
		m := o.run(nonstreamOrderMessage)
		p := aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: ev.AssistantRef, ImageMIME: ev.AssistantMIME}
		if ev.Kind == aipapi.EventAssistantFileRef {
			p = aipapi.Part{Kind: aipapi.PartFileRef, FileRef: ev.AssistantRef, FileMIME: ev.AssistantMIME, FileName: ev.AssistantName}
		}
		m.media = append(m.media, p)
	case aipapi.EventReasoningPart:
		if ev.Reasoning == nil {
			return
		}
		if aipapi.NormalizeReasoningDialect(ev.Reasoning.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
			return
		}
		o.markers = append(o.markers, nonstreamOrderMarker{
			kind:         nonstreamOrderExactReasoning,
			exactOrdinal: o.exactCount,
		})
		o.exactCount++
	case aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta:
		id := ev.ToolCallID
		if id == "" {
			return
		}
		if o.seenTools == nil {
			o.seenTools = make(map[string]struct{})
		}
		if _, ok := o.seenTools[id]; ok {
			return
		}
		o.seenTools[id] = struct{}{}
		o.markers = append(o.markers, nonstreamOrderMarker{
			kind:         nonstreamOrderTool,
			toolCallID:   id,
			customItemID: ev.ProviderToolItemID,
		})
	}
}

type orderTeeStream struct {
	inner aipapi.EventStream
	order *nonstreamOutputOrder
}

func (s *orderTeeStream) Recv(ctx context.Context) (aipapi.Event, error) {
	ev, err := s.inner.Recv(ctx)
	if err != nil {
		return ev, err
	}
	s.order.observe(ev)
	return ev, nil
}

func (s *orderTeeStream) Close() error {
	return s.inner.Close()
}
