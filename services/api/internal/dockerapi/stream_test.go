// Tests for splitting Docker's multiplexed output (stream.go).

package dockerapi

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// frame is one frame of a multiplexed stream: stream's header, then s.
func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

// TestDemux splits interleaved frames by stream, and fails on a cut-off one.
func TestDemux(t *testing.T) {
	in := append(append(frame(1, "out 1\n"), frame(2, "err\n")...), frame(1, "out 2\n")...)
	var out, errs bytes.Buffer
	if err := Demux(bytes.NewReader(in), &out, &errs); err != nil {
		t.Fatal(err)
	}
	if out.String() != "out 1\nout 2\n" || errs.String() != "err\n" {
		t.Errorf("stdout %q, stderr %q", out.String(), errs.String())
	}
	if err := Demux(bytes.NewReader(in[:len(in)-3]), &out, &errs); err == nil {
		t.Error("a cut-off frame should be an error")
	}
}
