package realtimetest

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestWAVRoundTrip(t *testing.T) {
	pcm := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}
	for _, rate := range []int{16000, 24000} {
		encoded := EncodeWAV(pcm, rate)
		decoded, gotRate, err := DecodeWAV(encoded)
		if err != nil || gotRate != rate || !bytes.Equal(decoded, pcm) {
			t.Errorf("round trip rate=%d: got rate=%d err=%v equal=%v", rate, gotRate, err, bytes.Equal(decoded, pcm))
		}
	}
}

func TestDecodeWAVRejects(t *testing.T) {
	valid := EncodeWAV([]byte{0x01, 0x02}, 16000)
	mutate := func(offset int, value byte) []byte {
		out := append([]byte(nil), valid...)
		out[offset] = value
		return out
	}
	cases := map[string][]byte{
		"stereo":    mutate(22, 2),
		"8-bit":     mutate(34, 8),
		"non-PCM":   mutate(20, 3),
		"truncated": valid[:20],
		"bad magic": mutate(0, 'X'),
		"no data":   valid[:36],
	}
	for name, data := range cases {
		if _, _, err := DecodeWAV(data); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDecodeWAVStreamingSize(t *testing.T) {
	pcm := []byte{0x0A, 0x0B, 0x0C, 0x0D}
	encoded := EncodeWAV(pcm, 24000)
	binary.LittleEndian.PutUint32(encoded[4:8], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(encoded[40:44], 0xFFFFFFFF)
	decoded, rate, err := DecodeWAV(encoded)
	if err != nil || rate != 24000 || !bytes.Equal(decoded, pcm) {
		t.Fatalf("streaming decode: rate=%d err=%v equal=%v", rate, err, bytes.Equal(decoded, pcm))
	}

	// The sentinel means "everything after the data header", including
	// bytes beyond the nominal PCM payload.
	streamed := append(append([]byte(nil), encoded...), 0x0E, 0x0F)
	decoded, rate, err = DecodeWAV(streamed)
	if err != nil || rate != 24000 || !bytes.Equal(decoded, []byte{0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F}) {
		t.Fatalf("streaming decode with trailing bytes: rate=%d err=%v decoded=%x", rate, err, decoded)
	}
}

func TestDecodeWAVBoundedSize(t *testing.T) {
	pcm := []byte{0x01, 0x02, 0x03, 0x04}
	encoded := EncodeWAV(pcm, 16000)
	// Declare fewer bytes than follow the data header: only the declared
	// payload may be returned.
	binary.LittleEndian.PutUint32(encoded[40:44], 2)
	decoded, rate, err := DecodeWAV(encoded)
	if err != nil || rate != 16000 || !bytes.Equal(decoded, pcm[:2]) {
		t.Fatalf("bounded decode: rate=%d err=%v decoded=%x", rate, err, decoded)
	}
}

func TestDecodeWAVTruncatedData(t *testing.T) {
	encoded := EncodeWAV([]byte{0x01, 0x02}, 16000)
	binary.LittleEndian.PutUint32(encoded[40:44], 8) // only 2 bytes follow
	if _, _, err := DecodeWAV(encoded); err == nil {
		t.Fatal("expected truncated data chunk error")
	}
}

func TestDecodeWAVHugeSkipChunk(t *testing.T) {
	// A non-data chunk claiming the sentinel size runs past EOF. The scan
	// must end with "no data chunk found" on 32-bit and 64-bit alike; a
	// wrapped int conversion would instead land inside the chunk body and
	// decode the fake data chunk planted there.
	base := EncodeWAV([]byte{0x01, 0x02, 0x03, 0x04}, 16000)
	list := []byte{'L', 'I', 'S', 'T', 0xFF, 0xFF, 0xFF, 0xFF}
	fake := EncodeWAV([]byte{0xAA, 0xBB}, 16000)[36:] // data chunk inside the LIST body
	modified := append([]byte(nil), base[:36]...)
	modified = append(modified, list...)
	modified = append(modified, fake...)
	modified = append(modified, base[36:]...)
	_, _, err := DecodeWAV(modified)
	if err == nil || err.Error() != "realtimetest: no data chunk found" {
		t.Fatalf("huge skip chunk: got err=%v, want %q", err, "realtimetest: no data chunk found")
	}
}

func TestDecodeWAVExtraChunks(t *testing.T) {
	pcm := []byte{0x01, 0x02, 0x03, 0x04}
	base := EncodeWAV(pcm, 16000)
	for _, info := range []string{"INFO", "INF"} { // even and odd chunk sizes
		list := []byte{'L', 'I', 'S', 'T', byte(len(info)), 0, 0, 0}
		modified := append([]byte(nil), base[:36]...)
		modified = append(modified, list...)
		modified = append(modified, info...)
		if len(info)%2 == 1 {
			modified = append(modified, 0) // RIFF word-alignment pad byte
		}
		modified = append(modified, base[36:]...)
		binary.LittleEndian.PutUint32(modified[4:8], uint32(36+len(pcm)+len(list)+len(info)+len(info)%2))

		decoded, rate, err := DecodeWAV(modified)
		if err != nil || rate != 16000 || !bytes.Equal(decoded, pcm) {
			t.Fatalf("extra-chunk decode (info=%q): rate=%d err=%v equal=%v", info, rate, err, bytes.Equal(decoded, pcm))
		}
	}
}
