package conversationprojection

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// derivationCounter counts identity derivations and the exact identity preimage
// bytes a resolution would hash. The preimage is the canonical atom bytes that
// sha256 absorbs in HashAtom, so preimageBytes is hashed bytes, not payload.
type derivationCounter struct {
	calls         int
	preimageBytes int
}

func (c *derivationCounter) deriver() identityDeriver {
	return identityDeriver{
		message: func(m aipapi.Message) (MessageIdentity, error) {
			c.calls++
			atom, err := AtomOfMessage(m)
			if err != nil {
				return "", err
			}
			b, err := CanonicalAtomBytes(atom)
			if err != nil {
				return "", err
			}
			c.preimageBytes += len(b)
			return HashAtom(atom)
		},
		item: func(it aipapi.Item) (MessageIdentity, error) {
			c.calls++
			atom, err := AtomOfItem(it)
			if err != nil {
				return "", err
			}
			b, err := CanonicalAtomBytes(atom)
			if err != nil {
				return "", err
			}
			c.preimageBytes += len(b)
			return HashAtom(atom)
		},
	}
}

// distinctText returns a unique payload per index so no fixture can make
// repeated derivations look like a legitimate single read.
func distinctText(prefix string, i, size int) string {
	filler := byte('a' + i%26)
	var b strings.Builder
	b.Grow(size)
	fmt.Fprintf(&b, "%s-%04d-", prefix, i)
	for b.Len() < size {
		b.WriteByte(filler)
		b.WriteByte(byte('0' + (b.Len()+i)%10))
	}
	return b.String()[:size]
}

func legacyTailCall(n, messageBytes int) (aipapi.Call, int) {
	instructions := []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: distinctText("sys", 0, messageBytes)}}}}
	messages := make([]aipapi.Message, 0, n)
	payload := 0
	for i := range n {
		role := aipapi.RoleAssistant
		if i%2 == 0 || i == n-1 {
			role = aipapi.RoleUser
		}
		text := distinctText("msg", i, messageBytes)
		payload += len(text)
		messages = append(messages, aipapi.Message{Role: role, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: text}}})
	}
	payload += len(instructions[0].Parts[0].Text)
	return aipapi.Call{Instructions: instructions, Messages: messages}, payload
}

func itemTailCall(n, partBytes int) (aipapi.Call, int) {
	items := make([]aipapi.Item, 0, n)
	payload := 0
	for i := range n {
		role := aipapi.RoleAssistant
		if i%2 == 0 || i == n-1 {
			role = aipapi.RoleUser
		}
		text := distinctText("item", i, partBytes)
		payload += len(text)
		items = append(items, aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("id-%d", i), Status: aipapi.ItemStatusCompleted,
			Role: role, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		})
	}
	return aipapi.Call{Items: items}, payload
}

func assertSingleDerivation(t *testing.T, gotCalls, wantCalls, preimage, payload int) {
	t.Helper()
	if gotCalls != wantCalls {
		t.Fatalf("identity derivations = %d, want %d (one per element); duplicate SHA-256 input", gotCalls, wantCalls)
	}
	if ratio := float64(preimage) / float64(payload); ratio > 1.05 {
		t.Fatalf("identity preimage / payload = %.4f, want <= 1.05", ratio)
	}
}

func TestResolveAfterIngressTailAnchor_DerivesEachIdentityOnce_Legacy(t *testing.T) {
	t.Parallel()
	call, payload := legacyTailCall(200, 5120)
	wantElements := len(call.Instructions) + len(call.Messages)

	var counter derivationCounter
	anchor, err := resolveAfterIngressTailAnchor(call, Snapshot{}, counter.deriver())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	canonical, err := ResolveAfterIngressTailAnchor(call, Snapshot{})
	if err != nil {
		t.Fatalf("canonical resolve: %v", err)
	}
	if anchor != canonical {
		t.Fatalf("anchor %s differs from canonical %s", anchor, canonical)
	}
	assertSingleDerivation(t, counter.calls, wantElements, counter.preimageBytes, payload)
}

func TestResolveAfterIngressTailAnchor_DerivesEachIdentityOnce_Items(t *testing.T) {
	t.Parallel()
	call, payload := itemTailCall(200, 5120)
	wantElements := len(call.Items)

	var counter derivationCounter
	anchor, err := resolveAfterIngressTailAnchor(call, Snapshot{}, counter.deriver())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	canonical, err := ResolveAfterIngressTailAnchor(call, Snapshot{})
	if err != nil {
		t.Fatalf("canonical resolve: %v", err)
	}
	if anchor != canonical {
		t.Fatalf("anchor %s differs from canonical %s", anchor, canonical)
	}
	assertSingleDerivation(t, counter.calls, wantElements, counter.preimageBytes, payload)
}

// TestResolveAfterIngressTailAnchor_DeriverPropagatesErrors proves the injected
// deriver keeps the existing error contract: a failing derivation surfaces at
// the same check a canonical derivation would.
func TestResolveAfterIngressTailAnchor_DeriverPropagatesErrors(t *testing.T) {
	t.Parallel()
	call, _ := legacyTailCall(4, 64)
	sentinel := fmt.Errorf("derivation failed")
	identify := identityDeriver{message: MessageIdentityOf, item: ItemIdentityOf}
	identify.message = func(aipapi.Message) (MessageIdentity, error) { return "", sentinel }
	_, err := resolveAfterIngressTailAnchor(call, Snapshot{}, identify)
	if err == nil || !strings.Contains(err.Error(), sentinel.Error()) {
		t.Fatalf("error = %v, want wrapped %v", err, sentinel)
	}
}

func TestResolveAfterIngressTailAnchor_RejectsTerminalBeforeHistory(t *testing.T) {
	t.Parallel()
	legacy, _ := legacyTailCall(4, 64)
	legacy.Messages[len(legacy.Messages)-1].Role = aipapi.RoleAssistant
	items, _ := itemTailCall(4, 64)
	items.Items[len(items.Items)-1].Role = aipapi.RoleAssistant
	for _, call := range []aipapi.Call{legacy, items} {
		var counter derivationCounter
		if _, err := resolveAfterIngressTailAnchor(call, Snapshot{}, counter.deriver()); err == nil {
			t.Fatal("accepted non-user terminal")
		}
		if counter.calls != 1 {
			t.Fatalf("terminal rejection hashed %d elements, want only the terminal", counter.calls)
		}
	}
}

func BenchmarkResolveAfterIngressTailAnchor_Legacy1MiB(b *testing.B) {
	call, payload := legacyTailCall(200, 5120)
	b.SetBytes(int64(payload))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ResolveAfterIngressTailAnchor(call, Snapshot{}); err != nil {
			b.Fatalf("resolve: %v", err)
		}
	}
}

func BenchmarkResolveAfterIngressTailAnchor_Items1MiB(b *testing.B) {
	call, payload := itemTailCall(200, 5120)
	b.SetBytes(int64(payload))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ResolveAfterIngressTailAnchor(call, Snapshot{}); err != nil {
			b.Fatalf("resolve: %v", err)
		}
	}
}
