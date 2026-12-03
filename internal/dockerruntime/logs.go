package dockerruntime

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/moby/moby/client"
)

const (
	logByteLimit = 32 * 1024
	logLineLimit = 20
)

// StreamCandidateLogs forwards a bounded tail of known demo events. Other log
// text is replaced before it reaches the caller's writer.
func (r *CandidateRuntime) StreamCandidateLogs(ctx context.Context, id string, dst io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	candidate, err := r.InspectCandidate(ctx, id)
	if err != nil {
		return err
	}
	stream, err := r.runtime.cli.ContainerLogs(ctx, candidate.ID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       "20",
	})
	if err != nil {
		return fmt.Errorf("read candidate logs: %w", err)
	}
	defer stream.Close()
	return streamDemoLogFrames(stream, dst)
}

func streamDemoLogFrames(src io.Reader, dst io.Writer) error {
	header := make([]byte, 8)
	payload := make([]byte, logByteLimit)
	remaining := logByteLimit
	lines := 0
	for remaining >= len(header) && lines < logLineLimit {
		if _, err := io.ReadFull(src, header); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("read Docker log header: %w", err)
		}
		remaining -= len(header)
		size := binary.BigEndian.Uint32(header[4:])
		if size > uint32(remaining) {
			break
		}
		if _, err := io.ReadFull(src, payload[:size]); err != nil {
			return fmt.Errorf("read Docker log payload: %w", err)
		}
		remaining -= int(size)
		if header[0] != 1 && header[0] != 2 {
			return fmt.Errorf("unexpected Docker log stream type %d", header[0])
		}
		for line := range strings.SplitSeq(strings.TrimSuffix(string(payload[:size]), "\n"), "\n") {
			if line == "" {
				continue
			}
			if lines == logLineLimit {
				break
			}
			if line != "demo server starting" {
				line = "[redacted]"
			}
			if _, err := fmt.Fprintln(dst, line); err != nil {
				return err
			}
			lines++
		}
	}
	return nil
}
