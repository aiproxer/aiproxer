package blobread

import (
	"bytes"
	"crypto/sha256"
	"encoding"
	"hash"
)

// MarshalHashState clones a hash state via its binary marshaling.
func MarshalHashState(h hash.Hash) ([]byte, bool) {
	if h == nil {
		return nil, false
	}
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return nil, false
	}
	b, err := m.MarshalBinary()
	if err != nil {
		return nil, false
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out, true
}

// RestoreHashState restores an independent hash from cloned state bytes.
// The stored bytes are never shared with the live hash.
func RestoreHashState(state []byte) (hash.Hash, bool) {
	if len(state) == 0 {
		return nil, false
	}
	cloned := make([]byte, len(state))
	copy(cloned, state)
	defer clear(cloned)
	h := sha256.New()
	u, ok := h.(encoding.BinaryUnmarshaler)
	if !ok || u.UnmarshalBinary(cloned) != nil {
		return nil, false
	}
	return h, true
}

// CloneHashState validates serialized hash state by restoring and
// re-marshaling it, then returns an independent clone.
func CloneHashState(state []byte) ([]byte, bool) {
	h, ok := RestoreHashState(state)
	if !ok {
		return nil, false
	}
	out, ok := MarshalHashState(h)
	if !ok || !bytes.Equal(out, state) {
		return nil, false
	}
	return out, true
}
