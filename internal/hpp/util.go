package hpp

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

func toMap(v any) map[string]any {
	if v == nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if raw, err := json.Marshal(v); err == nil {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			return m
		}
	}
	return nil
}

func toSlice(v any) ([]any, bool) {
	if v == nil {
		return nil, false
	}
	if a, ok := v.([]any); ok {
		return a, true
	}
	return nil, false
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case uint64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return math.NaN()
}

func asString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func stringArg(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := asString(m[key])
	return s
}

func boolArg(m map[string]any, key string, fallback bool) bool {
	if m == nil {
		return fallback
	}
	if b, ok := m[key].(bool); ok {
		return b
	}
	return fallback
}

func isFiniteNonNegative(v any) (float64, bool) {
	n := asFloat(v)
	return n, !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0
}

func isNonNegativeInt(v any) bool {
	n := asFloat(v)
	return !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0 && n == math.Trunc(n)
}

func isPositiveInt(v any) bool {
	n := asFloat(v)
	return !math.IsNaN(n) && !math.IsInf(n, 0) && n > 0 && n == math.Trunc(n)
}

func runeLen(s string) int {
	return utf8.RuneCountInString(s)
}

func takeRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

func cloneJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = cloneJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneJSON(item)
		}
		return out
	default:
		return v
	}
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func jsonUnmarshal(text string, v any) error {
	return json.Unmarshal([]byte(text), v)
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d-%d", nowMS(), time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
