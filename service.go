package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"hghub/internal/hpp"

	"github.com/wailsapp/wails/v3/pkg/application"
)

type bridgeEnvelope struct {
	OK    bool `json:"ok"`
	Value any  `json:"value,omitempty"`
	Error any  `json:"error,omitempty"`
}

type BridgeService struct {
	app         *application.App
	window      *application.WebviewWindow
	manager     *hpp.PluginManager
	dataDir     string
	alwaysOnTop atomic.Bool
	state       *windowStateStore
}

func encodeEnvelope(value any, err error) string {
	var env bridgeEnvelope
	if err != nil {
		env.OK = false
		env.Error = hpp.AsPluginError(err)
	} else {
		env.OK = true
		env.Value = value
	}
	raw, marshalErr := json.Marshal(env)
	if marshalErr != nil {
		fallback, _ := json.Marshal(bridgeEnvelope{OK: false, Error: hpp.Internal("无法序列化返回值")})
		return string(fallback)
	}
	return string(raw)
}

func decodeParams(raw string) (map[string]any, error) {
	if raw == "" {
		return map[string]any{}, nil
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		return nil, hpp.Invalid("参数格式无效")
	}
	if params == nil {
		params = map[string]any{}
	}
	return params, nil
}

// Manage is the HPP host dispatcher consumed by the frontend plugin client.
func (s *BridgeService) Manage(action string, paramsJSON string) string {
	params, err := decodeParams(paramsJSON)
	if err != nil {
		return encodeEnvelope(nil, err)
	}
	value, err := hpp.Dispatch(s.manager, action, params)
	return encodeEnvelope(value, err)
}

// Invoke adapts the original application command surface to native Wails services.
func (s *BridgeService) Invoke(command string, argsJSON string) string {
	args, err := decodeParams(argsJSON)
	if err != nil {
		return encodeEnvelope(nil, err)
	}
	value, err := s.invoke(command, args)
	return encodeEnvelope(value, err)
}

func (s *BridgeService) invoke(command string, args map[string]any) (any, error) {
	switch command {
	case "app_boot":
		return map[string]any{"strict_security": hpp.StrictSecurity()}, nil
	case "security_set":
		strict, ok := args["strict"].(bool)
		if !ok {
			return nil, hpp.Invalid("缺少 strict")
		}
		if err := hpp.SetStrictSecurity(strict); err != nil {
			return nil, hpp.Internal(err.Error())
		}
		return hpp.StrictSecurity(), nil
	case "debug_log":
		msg, _ := args["msg"].(string)
		if err := appendDebugLog(s.dataDir, msg); err != nil {
			return nil, hpp.Internal(err.Error())
		}
		return nil, nil
	case "open_url":
		raw, _ := args["url"].(string)
		target, err := hpp.ParseTarget(raw)
		if err != nil {
			return nil, hpp.Invalid(err.Error())
		}
		if err := s.app.Browser.OpenURL(target.String()); err != nil {
			return nil, hpp.Internal(err.Error())
		}
		return nil, nil
	case "open_external_media":
		raw, _ := args["url"].(string)
		if err := hpp.ValidateURL(raw, true, true); err != nil {
			return nil, err
		}
		if err := s.app.Browser.OpenURL(raw); err != nil {
			return nil, hpp.Internal(err.Error())
		}
		return nil, nil
	case "pick_plugin_files":
		paths, err := s.app.Dialog.OpenFile().
			CanChooseFiles(true).
			CanChooseDirectories(false).
			AddFilter("HPP 插件或列表", "*.js;*.mjs;*.json").
			PromptForMultipleSelection()
		if err != nil {
			return nil, hpp.Internal("无法打开文件选择器")
		}
		if paths == nil {
			paths = []string{}
		}
		return paths, nil
	case "pick_plugin_directory":
		return nil, hpp.NewError("UNSUPPORTED", "此平台请直接选择本地列表文件")
	case "set_orientation":
		return nil, hpp.NewError("UNSUPPORTED", "当前平台不支持原生屏幕方向切换")
	case "set_immersive":
		return nil, nil
	case "set_system_bar_color":
		return nil, nil
	case "plugin:app|exit":
		go s.app.Quit()
		return nil, nil
	case "plugin:window|minimize":
		s.window.Minimise()
		return nil, nil
	case "plugin:window|maximize":
		s.window.Maximise()
		return nil, nil
	case "plugin:window|toggle_maximize":
		s.window.ToggleMaximise()
		return nil, nil
	case "plugin:window|unmaximize":
		s.window.UnMaximise()
		return nil, nil
	case "plugin:window|close":
		s.window.Close()
		return nil, nil
	case "plugin:window|start_dragging":
		s.window.HandleMessage("wails:drag")
		return nil, nil
	case "plugin:window|start_resize":
		direction, _ := args["direction"].(string)
		switch direction {
		case "East", "east":
			direction = "e"
		case "West", "west":
			direction = "w"
		case "North", "north":
			direction = "n"
		case "South", "south":
			direction = "s"
		case "NorthEast", "northEast":
			direction = "ne"
		case "NorthWest", "northWest":
			direction = "nw"
		case "SouthEast", "southEast":
			direction = "se"
		case "SouthWest", "southWest":
			direction = "sw"
		}
		s.window.HandleMessage("wails:resize:" + direction)
		return nil, nil
	case "plugin:window|is_maximized":
		return s.window.IsMaximised(), nil
	case "plugin:window|is_fullscreen":
		return s.window.IsFullscreen(), nil
	case "plugin:window|is_always_on_top":
		return s.alwaysOnTop.Load(), nil
	case "plugin:window|set_always_on_top":
		value, ok := args["value"].(bool)
		if !ok {
			return nil, hpp.Invalid("缺少 value")
		}
		s.window.SetAlwaysOnTop(value)
		s.alwaysOnTop.Store(value)
		return nil, nil
	default:
		return nil, hpp.Invalid("未知命令 " + command)
	}
}

var debugLogMu sync.Mutex

func appendDebugLog(dir, message string) error {
	debugLogMu.Lock()
	defer debugLogMu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	prefix := fmt.Sprintf("[%s] [pid=%d] ", at, os.Getpid())
	var record []byte
	for _, line := range splitLines(message) {
		record = append(record, prefix...)
		record = append(record, line...)
		record = append(record, '\n')
	}
	if len(record) == 0 {
		record = append(record, prefix...)
		record = append(record, '\n')
	}
	f, err := os.OpenFile(filepath.Join(dir, "debug.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(record)
	return err
}

func splitLines(s string) []string {
	s = replaceAllNewlines(s)
	if s == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start <= len(s)-1 {
		lines = append(lines, s[start:])
	} else if len(s) > 0 && s[len(s)-1] == '\n' && start == len(s) {
		lines = append(lines, "")
	}
	return lines
}

func replaceAllNewlines(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				continue
			}
			out = append(out, '\n')
			continue
		}
		out = append(out, s[i])
	}
	return string(out)
}

func defaultDataDir() string {
	const identifier = "com.hghub.player"
	switch runtime.GOOS {
	case "darwin":
		if home, err := os.UserConfigDir(); err == nil {
			return filepath.Join(home, identifier)
		}
	case "linux":
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			return filepath.Join(xdg, identifier)
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "share", identifier)
		}
	default:
		if cfg, err := os.UserConfigDir(); err == nil {
			return filepath.Join(cfg, identifier)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "."+identifier)
	}
	return identifier
}
