package repair

import (
	"bytes"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type orderedObject struct {
	keys   []string
	values map[string]any
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := jsoncodec.Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		vb, err := jsoncodec.Marshal(o.values[k])
		if err != nil {
			return nil, err
		}
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func objectFields(v any) (keys []string, values map[string]any, ok bool) {
	switch t := v.(type) {
	case orderedObject:
		return t.keys, t.values, true
	case map[string]any:
		keys = make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		return keys, t, true
	default:
		return nil, nil, false
	}
}
