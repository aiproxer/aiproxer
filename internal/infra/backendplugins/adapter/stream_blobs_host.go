package adapter

import (
	"crypto/sha256"
	"errors"
	"io"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

var errStreamedBlobCanceled = errors.New("adapter: streamed blob transfer canceled")

// streamInvocationBlobs feeds the start-frame descriptors after the start
// frame. It owns one reader at a time and sends bounded chunks through the same
// bounded host-frame channel as every other client frame.
func (s *managedStream) streamInvocationBlobs(blobs []backendplugin.InvocationBlob) {
	for i := range blobs {
		err := safety.Call(safety.BoundaryBackend, "connector_blob_transfer", func() error { return s.streamOneInvocationBlob(&blobs[i]) })
		if err != nil {
			if errors.Is(err, errStreamedBlobCanceled) || s.ctx.Err() != nil {
				return
			}
			s.abortInvocationBlob(blobs[i].ID)
			return
		}
	}
}

func (s *managedStream) streamOneInvocationBlob(blob *backendplugin.InvocationBlob) error {
	if blob == nil || blob.Source == nil {
		return backendplugin.ErrStreamedBlobTransfer
	}
	reader, err := blob.Source.Open()
	if err != nil {
		return backendplugin.ErrStreamedBlobTransfer
	}
	closeReader := sync.OnceValue(reader.Close)
	defer func() { _ = closeReader() }()

	digest := sha256.New()
	var offset uint64
	var final []byte
	for offset < blob.Length {
		if s.ctx.Err() != nil || s.cancelState.interrupted() {
			return errStreamedBlobCanceled
		}
		n := min(blob.Length-offset, backendplugin.DefaultStreamedBlobChunkBytes)
		data := make([]byte, int(n))
		if err := readBlobChunk(reader, data); err != nil {
			return backendplugin.ErrStreamedBlobTransfer
		}
		digest.Write(data)
		if offset+n == blob.Length {
			final = data
			break
		}
		if err := s.sendInvocationBlobChunk(blob.ID, offset, data, false); err != nil {
			return err
		}
		offset += n
	}
	var actual [32]byte
	copy(actual[:], digest.Sum(nil))
	if actual != blob.SHA256 {
		return backendplugin.ErrStreamedBlobCorrupt
	}
	var extra [1]byte
	if err := readBlobChunk(reader, extra[:]); err != io.EOF {
		return backendplugin.ErrStreamedBlobTransfer
	}
	if err := closeReader(); err != nil {
		return backendplugin.ErrStreamedBlobTransfer
	}
	if s.cancelState.interrupted() {
		return errStreamedBlobCanceled
	}
	return s.sendInvocationBlobChunk(blob.ID, offset, final, true)
}

func readBlobChunk(reader io.Reader, data []byte) error {
	for len(data) > 0 {
		n, err := reader.Read(data)
		data = data[n:]
		if err != nil {
			if err == io.EOF && len(data) == 0 {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

func (s *managedStream) sendInvocationBlobChunk(id string, offset uint64, data []byte, final bool) error {
	frame := backendplugin.ClientFrame{
		Kind:       backendplugin.ClientFrameBlobChunk,
		InstanceID: s.opt.InstanceID,
		BlobChunk: &backendplugin.InvocationBlobChunk{
			ID:     id,
			Offset: offset,
			Data:   data,
			Final:  final,
		},
	}
	select {
	case s.hostFrames <- frame:
		return nil
	case <-s.ctx.Done():
		return errStreamedBlobCanceled
	case <-s.done:
		return errStreamedBlobCanceled
	}
}

func (s *managedStream) abortInvocationBlob(id string) {
	frame := backendplugin.ClientFrame{
		Kind:       backendplugin.ClientFrameBlobChunk,
		InstanceID: s.opt.InstanceID,
		BlobChunk:  &backendplugin.InvocationBlobChunk{ID: id, Abort: true},
	}
	select {
	case s.hostFrames <- frame:
	case <-s.ctx.Done():
	case <-s.done:
	}
}
