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
}

func TestDecodeWAVExtraChunks(t *testing.T) {
	pcm := []byte{0x01, 0x02, 0x03, 0x04}
	base := EncodeWAV(pcm, 16000)
	list := []byte{'L', 'I', 'S', 'T', 4, 0, 0, 0, 'I', 'N', 'F', 'O'}
	modified := append([]byte(nil), base[:36]...)
	modified = append(modified, list...)
	modified = append(modified, base[36:]...)
	binary.LittleEndian.PutUint32(modified[4:8], uint32(36+len(pcm)+len(list)))

	decoded, rate, err := DecodeWAV(modified)
	if err != nil || rate != 16000 || !bytes.Equal(decoded, pcm) {
		t.Fatalf("extra-chunk decode: rate=%d err=%v equal=%v", rate, err, bytes.Equal(decoded, pcm))
	}
}
