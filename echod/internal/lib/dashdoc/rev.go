package dashdoc

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
)

// CanonicalJSON emits deterministic JSON with sorted object keys, no HTML escaping, and
// normalized numbers (e.g., 1.0 -> 1, -0 -> 0) so identical documents round-tripped through
// Go and a browser always yield the exact same revision hash.
func CanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonical(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func computeRev(m map[string]any) (string, error) {
	b, err := CanonicalJSON(m)
	if err != nil {
		return "", err
	}
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])[:12], nil
}

func writeCanonical(buf *bytes.Buffer, v any) error {
	switch tv := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if tv {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writeJSONString(buf, tv)
	case int:
		buf.WriteString(strconv.Itoa(tv))
	case int64:
		buf.WriteString(strconv.FormatInt(tv, 10))
	case uint64:
		buf.WriteString(strconv.FormatUint(tv, 10))
	case float64:
		writeCanonicalFloat(buf, tv)
	case json.Number:
		if i, err := tv.Int64(); err == nil {
			buf.WriteString(strconv.FormatInt(i, 10))
		} else if f, err := tv.Float64(); err == nil {
			writeCanonicalFloat(buf, f)
		} else {
			writeJSONString(buf, tv.String())
		}
	case []any:
		buf.WriteByte('[')
		for i, elem := range tv {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(tv))
		for k := range tv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, k)
			buf.WriteByte(':')
			if err := writeCanonical(buf, tv[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		b, err := json.Marshal(tv)
		if err != nil {
			return fmt.Errorf("canonical encode %T: %w", tv, err)
		}
		var norm any
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&norm); err != nil {
			return err
		}
		return writeCanonical(buf, norm)
	}
	return nil
}

func writeCanonicalFloat(buf *bytes.Buffer, f float64) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
		buf.WriteByte('0')
		return
	}
	if math.Trunc(f) == f && f >= -9007199254740992 && f <= 9007199254740992 {
		buf.WriteString(strconv.FormatInt(int64(f), 10))
		return
	}
	buf.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
}

func writeJSONString(buf *bytes.Buffer, s string) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b := tmp.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	buf.Write(b)
}
