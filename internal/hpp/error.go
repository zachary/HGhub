package hpp

import (
	"fmt"
	"time"
)

type PluginError struct {
	Code            string  `json:"code"`
	Message         string  `json:"message"`
	Details         any     `json:"details,omitempty"`
	RetryAfterSec   *uint64 `json:"retryAfterSec,omitempty"`
	Retryable       *bool   `json:"retryable,omitempty"`
	PluginID        string  `json:"pluginId,omitempty"`
	PlaybackChoices any     `json:"playbackChoices,omitempty"`
}

func (e *PluginError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func NewError(code, message string) *PluginError {
	return &PluginError{Code: code, Message: message}
}

func Invalid(message string) *PluginError {
	return NewError("INVALID_ARGUMENT", message)
}

func Internal(message string) *PluginError {
	return NewError("INTERNAL", message)
}

func Cancelled() *PluginError {
	return NewError("CANCELLED", "调用已取消")
}

func Timeout() *PluginError {
	return NewError("TIMEOUT", "插件调用超时")
}

func AsPluginError(err error) *PluginError {
	if err == nil {
		return nil
	}
	if pe, ok := err.(*PluginError); ok {
		return pe
	}
	return Internal(err.Error())
}

func nowMS() uint64 {
	return uint64(time.Now().UnixMilli())
}
