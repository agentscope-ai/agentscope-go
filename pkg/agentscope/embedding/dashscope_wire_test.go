package embedding

import (
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// The DashScope multimodal data URL must keep the raw media type (board #239
// item 2 normalization is matching-side only).
func TestDashScopeDataURLStaysRaw(t *testing.T) {
	raw := "Image/PNG; charset=binary"
	db := &message.DataBlock{Type: "data", Source: message.Base64Source{Type: "base64", MediaType: raw, Data: "AA=="}}
	m := &DashScopeMultimodalEmbeddingModel{}
	out := m.formatDataBlock(db)
	img, _ := out["image"].(string)
	if !strings.HasPrefix(img, "data:"+raw+";base64,") {
		t.Fatalf("data URL = %q, want raw media type %q preserved", img, raw)
	}
}
