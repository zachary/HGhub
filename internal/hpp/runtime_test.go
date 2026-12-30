package hpp

import (
	"testing"
)

func TestDebugInspectLoop(t *testing.T) {
	plugin := samplePlugin("fixture.lazy", "1.0.0")
	for i := 0; i < 50; i++ {
		_, methods, err := InspectWithMethods(plugin, map[string]any{}, nil, MediaCapabilities{Codecs: []string{}, Formats: []string{}}, false)
		if err != nil {
			t.Fatalf("iter %d: %v details=%#v", i, err, hppDetails(err))
		}
		if len(methods) == 0 {
			t.Fatalf("iter %d: no methods", i)
		}
	}
}
