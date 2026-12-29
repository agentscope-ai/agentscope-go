package realtimetest

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// EncodeWAV wraps PCM16 mono samples in a canonical 44-byte-header WAV file.
// It is the offline audio sink for stage-1 checks (issue #66): no sample-rate
// conversion is performed; sampleRate is recorded as given.
func EncodeWAV(pcm []byte, sampleRate int) []byte {
	const channels, bitsPerSample = 1, 16
	byteRate := sampleRate * channels * bitsPerSample / 8
	blockAlign := channels * bitsPerSample / 8
	dataSize := len(pcm)
	riffSize := 36 + dataSize

	buf := make([]byte, 44+dataSize)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(riffSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], channels)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(byteRate))
	binary.LittleEndian.PutUint16(buf[32:34], uint16(blockAlign))
	binary.LittleEndian.PutUint16(buf[34:36], bitsPerSample)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))
	copy(buf[44:], pcm)
	return buf
}

// DecodeWAV extracts PCM16 mono samples and the sample rate from a WAV file.
// It rejects non-PCM, non-mono and non-16-bit audio (the stage-1 scope) and
// accepts streaming files whose data size is 0xFFFFFFFF (everything after the
// data header is raw PCM). Extra chunks (for example LIST) are skipped.
func DecodeWAV(data []byte) (pcm []byte, sampleRate int, err error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, errors.New("realtimetest: not a RIFF/WAVE file")
	}
	var haveFmt bool
	var audioFormat, channels, bits int
	offset := 12
	for offset+8 <= len(data) {
		chunkID := string(data[offset : offset+4])
		// int64 holds the full uint32 range, so the 0xFFFFFFFF streaming
		// sentinel below compiles and compares correctly on 32-bit platforms.
		size := int64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		body := offset + 8
		switch chunkID {
		case "fmt ":
			if size < 16 || body+16 > len(data) {
				return nil, 0, errors.New("realtimetest: truncated fmt chunk")
			}
			audioFormat = int(binary.LittleEndian.Uint16(data[body : body+2]))
			channels = int(binary.LittleEndian.Uint16(data[body+2 : body+4]))
			sampleRate = int(binary.LittleEndian.Uint32(data[body+4 : body+8]))
			bits = int(binary.LittleEndian.Uint16(data[body+14 : body+16]))
			haveFmt = true
		case "data":
			if !haveFmt {
				return nil, 0, errors.New("realtimetest: data chunk before fmt")
			}
			if audioFormat != 1 || channels != 1 || bits != 16 {
				return nil, 0, fmt.Errorf("realtimetest: unsupported WAV format (want PCM16 mono): format=%d channels=%d bits=%d", audioFormat, channels, bits)
			}
			if size == 0xFFFFFFFF {
				return data[body:], sampleRate, nil
			}
			if int64(body)+size > int64(len(data)) {
				return nil, 0, errors.New("realtimetest: truncated data chunk")
			}
			return data[body : body+int(size)], sampleRate, nil
		}
		next := int64(body) + size
		if size%2 == 1 {
			next++
		}
		if next <= int64(offset) {
			return nil, 0, errors.New("realtimetest: invalid chunk size")
		}
		if next > int64(len(data)) {
			// The chunk extends past EOF, so the scan is over; breaking here
			// also keeps the int conversion below safe on 32-bit platforms.
			break
		}
		offset = int(next)
	}
	return nil, 0, errors.New("realtimetest: no data chunk found")
}
