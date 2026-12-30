package hpp

import (
	"encoding/json"
	"fmt"
	"sync"
)

type LogBuffer struct {
	mu      sync.Mutex
	entries []map[string]any
	dropped uint64
}

func NewLogs() *LogBuffer {
	return &LogBuffer{entries: []map[string]any{}}
}

func fitLogText(text string, budget int) string {
	out := make([]rune, 0, len(text))
	for _, ch := range text {
		bytes := len(string(ch))
		switch ch {
		case '"', '\\', '\n', '\r', '\t', '\b', '\f':
			bytes = 2
		default:
			if ch < 0x20 {
				bytes = 6
			}
		}
		if bytes > budget {
			break
		}
		budget -= bytes
		out = append(out, ch)
	}
	return string(out)
}

func (l *LogBuffer) Push(level, text, requestID string, details any) {
	l.pushAt(nowMS(), level, text, requestID, details)
}

func (l *LogBuffer) pushAt(at uint64, level, text, requestID string, details any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := 0
	for i := len(l.entries) - 1; i >= 0; i-- {
		entryAt := uint64(asFloat(l.entries[i]["at"]))
		if entryAt+60000 <= at {
			break
		}
		recent++
		if recent >= 240 {
			l.dropped++
			return
		}
	}
	entry := map[string]any{"at": at, "level": level, "text": "", "requestId": requestID}
	raw, _ := json.Marshal(entry)
	room := max(0, 2048-len(raw))
	entry["text"] = fitLogText(text, room)
	if details != nil {
		entry["details"] = details
		if raw, err := json.Marshal(entry); err == nil && len(raw) > 2048 {
			entry["details"] = ""
			raw, _ = json.Marshal(entry)
			size := len(raw)
			if size <= 2048 {
				detailRaw, _ := json.Marshal(details)
				entry["details"] = fitLogText(string(detailRaw), max(0, 2048-size))
			} else {
				delete(entry, "details")
			}
		}
	}
	l.entries = append(l.entries, entry)
	if len(l.entries) > 2000 {
		l.entries = l.entries[len(l.entries)-2000:]
	}
}

func (l *LogBuffer) Snapshot() []any {
	l.mu.Lock()
	defer l.mu.Unlock()
	start := 0
	if l.dropped > 0 && len(l.entries) == 2000 {
		start = 1
	}
	result := make([]any, 0, len(l.entries)-start+1)
	for _, entry := range l.entries[start:] {
		result = append(result, cloneJSON(entry))
	}
	if l.dropped > 0 {
		result = append(result, map[string]any{
			"at": nowMS(), "level": "warn",
			"text":    fmt.Sprintf("日志超出速率限制，已丢弃 %d 行", l.dropped),
			"dropped": l.dropped,
		})
	}
	return result
}

func validationLog(logs *LogBuffer, level, text, requestID string) {
	logs.Push(level, text, requestID, nil)
}
