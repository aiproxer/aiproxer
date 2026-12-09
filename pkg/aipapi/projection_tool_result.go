package aipapi

import (
	"bytes"
	"fmt"
	"io"
	"math"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func rawToolResultOutput(content jsoncodec.RawMessage, blob *ContentBlob) (string, *ContentBlob, error) {
	if blob == nil {
		return toolResultOutput(content), nil, nil
	}
	r, err := blob.Open()
	if err != nil {
		return "", nil, fmt.Errorf("Part.Content: %w", err)
	}
	var input io.Reader = r
	if blob.Len() < math.MaxInt64 {
		input = io.LimitReader(r, blob.Len()+1)
	}
	probe := make([]byte, 4096)
	n := 0
	for n < len(probe) && err == nil {
		var read int
		read, err = input.Read(probe[n:])
		n += read
	}
	prefix := bytes.TrimLeft(probe[:n], " \t\r\n")
	borrow := len(prefix) > 0 && (prefix[0] == '{' || prefix[0] == '[')
	total := int64(n)
	data := probe[:n]
	if borrow {
		buffer := make([]byte, 32<<10)
		for err == nil {
			var read int
			read, err = input.Read(buffer)
			total += int64(read)
		}
	} else if err == nil {
		data, err = io.ReadAll(io.MultiReader(bytes.NewReader(data), input))
		total = int64(len(data))
	}
	closeErr := r.Close()
	if (err != nil && err != io.EOF) || closeErr != nil || total != blob.Len() {
		return "", nil, fmt.Errorf("Part.Content: %w", ErrContentBlobRead)
	}
	if borrow {
		return "", blob, nil
	}
	return toolResultOutput(data), nil, nil
}
