package hpp

import "slices"

type MediaCapabilities struct {
	Codecs  []string `json:"codecs"`
	Formats []string `json:"formats"`
}

func (m MediaCapabilities) Validate() error {
	validCodec := func(c string) bool { return slices.Contains([]string{"h264", "hevc", "av1"}, c) }
	validFormat := func(f string) bool { return slices.Contains([]string{"hls", "progressive"}, f) }
	if len(m.Codecs) > 3 || len(m.Formats) > 2 {
		return Invalid("播放能力列表无效")
	}
	for i, c := range m.Codecs {
		if !validCodec(c) || slices.Contains(m.Codecs[:i], c) {
			return Invalid("播放能力列表无效")
		}
	}
	for i, f := range m.Formats {
		if !validFormat(f) || slices.Contains(m.Formats[:i], f) {
			return Invalid("播放能力列表无效")
		}
	}
	if len(m.Formats) == 0 && len(m.Codecs) > 0 {
		return Invalid("播放能力列表无效")
	}
	return nil
}

func (m MediaCapabilities) Equal(other MediaCapabilities) bool {
	return slices.Equal(m.Codecs, other.Codecs) && slices.Equal(m.Formats, other.Formats)
}
