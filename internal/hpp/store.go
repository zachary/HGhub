package hpp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

func atomicWrite(path string, bytes []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temp := fmt.Sprintf("%s.%d.tmp", path, nowMS())
	f, err := os.Create(temp)
	if err != nil {
		return err
	}
	if _, err := f.Write(bytes); err != nil {
		f.Close()
		os.Remove(temp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(temp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		os.Remove(temp)
		return err
	}
	return nil
}

type storeEntry struct {
	Value   Transfer `json:"value"`
	Expires *uint64  `json:"expires,omitempty"`
}

type Store struct {
	path string
	mu   sync.Mutex
	data map[string]storeEntry
}

func OpenStore(path string) (*Store, error) {
	data := map[string]storeEntry{}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, Internal("插件存储损坏；原文件已保留")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return &Store{path: path, data: data}, nil
}

func (s *Store) Operation(op string, p Transfer) (Transfer, error) {
	args := toMap(p.JSON())
	if args == nil {
		args = map[string]any{}
	}
	key := stringArg(args, "key")
	if (op == "get" || op == "set" || op == "delete") && (key == "" || len(key) > 256) {
		return Transfer{}, Invalid("存储 key 必须为 1–256 UTF-8 字节")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := nowMS()
	next := make(map[string]storeEntry, len(s.data))
	for k, e := range s.data {
		if e.Expires == nil || *e.Expires > now {
			next[k] = e
		}
	}
	modified := false
	var result Transfer
	switch op {
	case "get":
		fields := map[string]Transfer{}
		_, found := next[key]
		fields["found"] = Transfer{T: "bool", V: found}
		if found {
			fields["value"] = next[key].Value
		}
		result = TransferObject(fields)
	case "keys":
		prefix := stringArg(args, "prefix")
		keys := make([]string, 0, len(next))
		for k := range next {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		arr := make([]any, len(keys))
		for i, k := range keys {
			arr[i] = k
		}
		result = FromJSON(arr)
	case "set":
		value, ok := p.Field("value")
		if !ok {
			return Transfer{}, Invalid("缺少存储 value")
		}
		if err := value.Validate(256 * 1024); err != nil {
			return Transfer{}, err
		}
		var expires *uint64
		if ttlRaw, ok := args["ttlSec"]; ok && ttlRaw != nil {
			ttl := asFloat(ttlRaw)
			if ttl < 0 || ttl != ttl {
				return Transfer{}, Invalid("ttlSec 无效")
			}
			ms := uint64(ttl * 1000)
			exp := now + ms
			expires = &exp
		}
		next[key] = storeEntry{Value: value, Expires: expires}
		usage := 0
		for k, e := range next {
			raw, _ := json.Marshal(e.Value.JSON())
			usage += len(k) + len(raw) + binarySize(e.Value)
		}
		if usage > 5*1024*1024 {
			return Transfer{}, NewError("STORAGE_FULL", "插件持久存储已满")
		}
		modified = true
		result = Transfer{T: "null"}
	case "delete":
		delete(next, key)
		modified = true
		result = Transfer{T: "null"}
	case "clear":
		next = map[string]storeEntry{}
		modified = true
		result = Transfer{T: "null"}
	default:
		return Transfer{}, Invalid("未知存储操作")
	}
	if modified {
		raw, err := json.Marshal(next)
		if err != nil {
			return Transfer{}, Internal("无法序列化存储")
		}
		if err := atomicWrite(s.path, raw); err != nil {
			return Transfer{}, err
		}
		s.data = next
	}
	return result, nil
}

func binarySize(v Transfer) int {
	switch v.T {
	case "bytes":
		b, _ := v.V.([]byte)
		return len(b)
	case "array":
		arr, _ := v.V.([]Transfer)
		total := 0
		for _, item := range arr {
			total += binarySize(item)
		}
		return total
	case "object":
		obj, _ := v.V.(map[string]Transfer)
		total := 0
		for _, item := range obj {
			total += binarySize(item)
		}
		return total
	}
	return 0
}
