package workspace

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"
)

// Execute runs a foreground login-shell command as user in /home/user.
// Nonzero process exits are results; transport and startup failures are errors.
// If a known process has not completed when the stream fails, a bounded,
// best-effort SIGKILL is sent. Cancellation does not destroy the sandbox.
func (w *E2BWorkspace) Execute(ctx context.Context, command string) (result *ExecResult, err error) {
	if err := w.prepareLease(ctx); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]any{"process": map[string]any{"cmd": "/bin/bash", "args": []string{"-l", "-c", command}, "cwd": w.BasePath()}, "stdin": false})
	if err != nil {
		return nil, err
	}
	var framed bytes.Buffer
	if err := writeE2BFrame(&framed, payload); err != nil {
		return nil, err
	}
	req, err := w.newRequest(ctx, http.MethodPost, w.envdURL+"/process.Process/Start", &framed, "application/connect+json", true)
	if err != nil {
		return nil, err
	}
	resp, err := w.send(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	mediaType, _, parseErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if parseErr != nil || mediaType != "application/connect+json" {
		return nil, fmt.Errorf("e2b: expected Connect JSON command stream")
	}
	state := &e2bProcessState{result: &ExecResult{}}
	defer func() {
		// Release the stream before opening the cleanup RPC, including when
		// the transport has a single connection per host.
		_ = resp.Body.Close()
		if state.pid == 0 || state.ended {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if killErr := w.rpc(cleanup, "process.Process/SendSignal", map[string]any{"process": map[string]any{"pid": state.pid}, "signal": "SIGNAL_SIGKILL"}, nil); killErr != nil {
			err = errors.Join(err, fmt.Errorf("e2b: terminate unfinished command: %w", killErr))
		}
	}()
	for {
		flags, data, frameErr := readE2BFrame(resp.Body)
		if frameErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("e2b: incomplete command stream: %w", frameErr)
		}
		switch flags {
		case 0:
			if err := state.consume(data); err != nil {
				return nil, err
			}
		case 2:
			var trailer struct {
				Error *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(data, &trailer); err != nil || bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
				return nil, fmt.Errorf("e2b: malformed Connect stream trailer")
			}
			if trailer.Error != nil {
				return nil, fmt.Errorf("e2b: command RPC %s: %s", trailer.Error.Code, trailer.Error.Message)
			}
			if !state.ended {
				return nil, fmt.Errorf("e2b: command stream missing process end event")
			}
			return state.result, nil
		default:
			return nil, fmt.Errorf("e2b: unsupported Connect frame flags %d", flags)
		}
	}
}

func writeE2BFrame(writer io.Writer, data []byte) error {
	var header [5]byte
	binary.BigEndian.PutUint32(header[1:], uint32(len(data)))
	if _, err := writer.Write(header[:]); err != nil {
		return err
	}
	_, err := writer.Write(data)
	return err
}
func readE2BFrame(reader io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(header[1:])
	if length > e2bResponseLimit {
		return 0, nil, fmt.Errorf("e2b: Connect frame exceeds 32 MiB")
	}
	data := make([]byte, int(length))
	if _, err := io.ReadFull(reader, data); err != nil {
		return 0, nil, err
	}
	return header[0], data, nil
}

type e2bProcessState struct {
	pid    uint32
	ended  bool
	result *ExecResult
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func (s *e2bProcessState) consume(data []byte) error {
	var message struct {
		Event *struct {
			Start *struct {
				PID uint32 `json:"pid"`
			} `json:"start"`
			Data *struct {
				Stdout []byte `json:"stdout"`
				Stderr []byte `json:"stderr"`
			} `json:"data"`
			End *struct {
				ExitCode int     `json:"exitCode"`
				Exited   bool    `json:"exited"`
				Status   string  `json:"status"`
				Error    *string `json:"error"`
			} `json:"end"`
			Keepalive *struct{} `json:"keepalive"`
		} `json:"event"`
	}
	if err := json.Unmarshal(data, &message); err != nil {
		return fmt.Errorf("e2b: decode process event: %w", err)
	}
	if message.Event == nil {
		return fmt.Errorf("e2b: missing process event")
	}
	event := message.Event
	count := 0
	if event.Start != nil {
		count++
	}
	if event.Data != nil {
		count++
	}
	if event.End != nil {
		count++
	}
	if event.Keepalive != nil {
		count++
	}
	if count != 1 || s.ended {
		return fmt.Errorf("e2b: invalid process event sequence")
	}
	switch {
	case event.Start != nil:
		if s.pid != 0 || event.Start.PID == 0 {
			return fmt.Errorf("e2b: invalid process start event")
		}
		s.pid = event.Start.PID
	case event.Keepalive != nil:
		if s.pid == 0 {
			return fmt.Errorf("e2b: keepalive before process start")
		}
	case event.Data != nil:
		if s.pid == 0 {
			return fmt.Errorf("e2b: output before process start")
		}
		if event.Data.Stdout != nil && event.Data.Stderr != nil {
			return fmt.Errorf("e2b: ambiguous process output")
		}
		if s.stdout.Len()+s.stderr.Len()+len(event.Data.Stdout)+len(event.Data.Stderr) > e2bResponseLimit {
			return fmt.Errorf("e2b: command output exceeds 32 MiB")
		}
		s.stdout.Write(event.Data.Stdout)
		s.stderr.Write(event.Data.Stderr)
	case event.End != nil:
		if s.pid == 0 {
			return fmt.Errorf("e2b: process end before start")
		}
		s.ended = true
		if event.End.ExitCode == 0 && event.End.Error != nil && *event.End.Error != "" {
			return fmt.Errorf("e2b: process failed: %s", *event.End.Error)
		}
		s.result.ExitCode = event.End.ExitCode
		s.result.Stdout = s.stdout.String()
		s.result.Stderr = s.stderr.String()
	}
	return nil
}
