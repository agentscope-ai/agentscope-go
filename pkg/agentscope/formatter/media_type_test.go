package formatter

import (
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// Matching accepts case/parameter variants (board #239 item 2), while wire
// output keeps the raw media type.
func TestSupportsMediaTypeNormalizedVariants(t *testing.T) {
	supported := []string{"image/*", "audio/*"}
	for _, raw := range []string{"Image/PNG", "IMAGE/PNG; charset=binary", " image/png ", "Audio/WAV; codecs=pcm"} {
		if !SupportsMediaType(supported, raw) {
			t.Errorf("SupportsMediaType(%v, %q) = false, want true", supported, raw)
		}
	}
	if SupportsMediaType(supported, "Video/MP4") {
		t.Error("video/mp4 should not match image/* or audio/*")
	}
}

// Custom supported patterns are publicly configurable; normalizing only the
// candidate must not break an uppercase pattern (review regression).
func TestSupportsMediaTypeCustomUppercasePattern(t *testing.T) {
	if !SupportsMediaType([]string{"image/PNG"}, "image/PNG") {
		t.Error("custom uppercase pattern image/PNG should match image/PNG")
	}
	if !SupportsMediaType([]string{"image/PNG"}, "Image/PNG; charset=binary") {
		t.Error("custom uppercase pattern should match normalized variant")
	}
	if !SupportsMediaType([]string{"Image/*"}, "image/png") {
		t.Error("custom uppercase glob should match lowercase candidate")
	}
}

func TestFormatDataBlockAudioCaseConsistent(t *testing.T) {
	blk := message.DataBlock{Type: "data", Source: message.Base64Source{Type: "base64", MediaType: "Audio/WAV", Data: "AA=="}}
	out, err := formatDataBlock(blk, []string{"audio/*"}, true)
	if err != nil {
		t.Fatalf("uppercase Audio/WAV should resolve subtype wav, got err %v", err)
	}
	if out == nil {
		t.Fatal("expected audio payload, got nil")
	}
}

func TestGeminiWireMimeTypeStaysRaw(t *testing.T) {
	raw := "Image/PNG; charset=binary"
	blk := message.DataBlock{Type: "data", Source: message.Base64Source{Type: "base64", MediaType: raw, Data: "AA=="}}
	out := formatGeminiDataBlock(blk)
	inline := out["inlineData"].(map[string]any)
	if inline["mimeType"] != raw {
		t.Fatalf("gemini mimeType = %v, want raw %q", inline["mimeType"], raw)
	}
}
