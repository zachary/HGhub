package hpp

import (
	"encoding/json"
	"math"
	"sort"
)

// Transfer is the tagged host/plugin value envelope used by prelude.js.
type Transfer struct {
	T string
	V any
}

func (t Transfer) MarshalJSON() ([]byte, error) {
	type wire struct {
		T string `json:"t"`
		V any    `json:"v,omitempty"`
	}
	return json.Marshal(wire{T: t.T, V: t.V})
}

func (t *Transfer) UnmarshalJSON(data []byte) error {
	type wire struct {
		T string          `json:"t"`
		V json.RawMessage `json:"v"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	t.T = w.T
	t.V = nil
	if len(w.V) > 0 && string(w.V) != "null" {
		value, err := decodeTransferValue(t.T, w.V)
		if err != nil {
			return err
		}
		t.V = value
	}
	return nil
}

func decodeTransferValue(kind string, raw json.RawMessage) (any, error) {
	switch kind {
	case "null":
		return nil, nil
	case "bool":
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return v, nil
	case "number":
		var v float64
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return v, nil
	case "string":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return v, nil
	case "bytes":
		var nums []float64
		if err := json.Unmarshal(raw, &nums); err != nil {
			return nil, err
		}
		b := make([]byte, len(nums))
		for i, n := range nums {
			b[i] = byte(n)
		}
		return b, nil
	case "array":
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		out := make([]Transfer, len(items))
		for i, item := range items {
			if err := json.Unmarshal(item, &out[i]); err != nil {
				return nil, err
			}
		}
		return out, nil
	case "object":
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		out := make(map[string]Transfer, len(fields))
		for key, item := range fields {
			var child Transfer
			if err := json.Unmarshal(item, &child); err != nil {
				return nil, err
			}
			out[key] = child
		}
		return out, nil
	default:
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return v, nil
	}
}

func FromJSON(v any) Transfer {
	switch x := v.(type) {
	case nil:
		return Transfer{T: "null"}
	case bool:
		return Transfer{T: "bool", V: x}
	case float64:
		return Transfer{T: "number", V: x}
	case float32:
		return Transfer{T: "number", V: float64(x)}
	case int:
		return Transfer{T: "number", V: float64(x)}
	case int64:
		return Transfer{T: "number", V: float64(x)}
	case uint64:
		return Transfer{T: "number", V: float64(x)}
	case json.Number:
		f, _ := x.Float64()
		return Transfer{T: "number", V: f}
	case string:
		return Transfer{T: "string", V: x}
	case []byte:
		return Transfer{T: "bytes", V: x}
	case []any:
		out := make([]Transfer, len(x))
		for i, item := range x {
			out[i] = FromJSON(item)
		}
		return Transfer{T: "array", V: out}
	case map[string]any:
		out := make(map[string]Transfer, len(x))
		for k, item := range x {
			out[k] = FromJSON(item)
		}
		return Transfer{T: "object", V: out}
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return Transfer{T: "null"}
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return Transfer{T: "null"}
		}
		return FromJSON(decoded)
	}
}

func (t Transfer) JSON() any {
	switch t.T {
	case "bool":
		b, _ := t.V.(bool)
		return b
	case "number":
		f := numberValue(t.V)
		if f == math.Trunc(f) && math.Abs(f) <= 9007199254740991 {
			return int64(f)
		}
		return f
	case "string":
		s, _ := t.V.(string)
		return s
	case "array":
		arr, _ := t.V.([]Transfer)
		out := make([]any, len(arr))
		for i, item := range arr {
			out[i] = item.JSON()
		}
		return out
	case "object":
		obj, _ := t.V.(map[string]Transfer)
		out := make(map[string]any, len(obj))
		for k, item := range obj {
			out[k] = item.JSON()
		}
		return out
	default:
		return nil
	}
}

func numberValue(v any) float64 {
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
	return 0
}

func (t Transfer) Field(key string) (Transfer, bool) {
	if t.T != "object" {
		return Transfer{}, false
	}
	obj, ok := t.V.(map[string]Transfer)
	if !ok {
		return Transfer{}, false
	}
	v, ok := obj[key]
	return v, ok
}

func (t Transfer) Bytes() ([]byte, error) {
	switch t.T {
	case "bytes":
		b, _ := t.V.([]byte)
		return b, nil
	case "string":
		s, _ := t.V.(string)
		return []byte(s), nil
	default:
		return nil, Invalid("需要字符串或 Uint8Array")
	}
}

func (t Transfer) Validate(max int) error {
	binary := 0
	var visit func(v Transfer, depth int) error
	visit = func(v Transfer, depth int) error {
		if depth > 32 {
			return Invalid("数据嵌套超过 32 层")
		}
		switch v.T {
		case "number":
			f := numberValue(v.V)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return Invalid("数字必须有限")
			}
		case "bytes":
			b, _ := v.V.([]byte)
			binary += len(b)
		case "array":
			arr, _ := v.V.([]Transfer)
			for _, item := range arr {
				if err := visit(item, depth+1); err != nil {
					return err
				}
			}
		case "object":
			obj, _ := v.V.(map[string]Transfer)
			keys := make([]string, 0, len(obj))
			for k := range obj {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if err := visit(obj[k], depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := visit(t, 0); err != nil {
		return err
	}
	raw, err := json.Marshal(t.JSON())
	if err != nil {
		return Invalid("无法传递数据")
	}
	if len(raw)+binary > max {
		return Invalid("可传递数据超过大小上限")
	}
	return nil
}

func TransferObject(fields map[string]Transfer) Transfer {
	return Transfer{T: "object", V: fields}
}
