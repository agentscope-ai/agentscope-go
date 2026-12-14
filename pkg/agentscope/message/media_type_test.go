package message

import "testing"

// NormalizeMediaType is the matching-side helper (board #239 item 2, Python
// #4318/#4259/#4258): case- and parameter-insensitive. GetMediaType stays raw so
// wire output and event round-trips are unaffected.
func TestNormalizeMediaType(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"image/png", "image/png"},
		{"Image/PNG", "image/png"},
		{"IMAGE/PNG", "image/png"},
		{"image/png; charset=binary", "image/png"},
		{" Image/PNG ; charset=binary ", "image/png"},
		{"audio/wav; codecs=pcm", "audio/wav"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeMediaType(tc.raw); got != tc.want {
			t.Errorf("NormalizeMediaType(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestDataBlockGetMediaTypeStaysRaw(t *testing.T) {
	raw := "Image/PNG; charset=binary"
	b := DataBlock{Type: "data", Source: Base64Source{Type: "base64", MediaType: raw, Data: "AA=="}}
	if got := b.GetMediaType(); got != raw {
		t.Fatalf("GetMediaType = %q, want raw %q (wire/event paths depend on raw)", got, raw)
	}
}
