// Streamed answers: a container's or an exec's output, copied to the caller's writers
// as it arrives, split into stdout and stderr when the daemon multiplexed them.

package dockerapi

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/url"
	"strings"
)

// Stream makes a request whose answer is a container's output and copies it to stdout
// and stderr, split apart if the daemon multiplexed it. It blocks until the output ends
// or ctx does (then it returns ctx's error); an answer cut off by the link is a
// *LinkError.
func (c *Client) Stream(ctx context.Context, method, path string, q url.Values, body any, stdout, stderr io.Writer) error {
	resp, err := c.Request(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Raw only when it says so; but an exec's output says raw-stream while multiplexed
	// (Docker 29, without a TTY, which tarmac's execs never have).
	if resp.Header.Get("Content-Type") == "application/vnd.docker.raw-stream" && !strings.HasPrefix(path, "/exec/") {
		_, err = io.Copy(stdout, resp.Body)
	} else {
		err = Demux(resp.Body, stdout, stderr)
	}
	if err != nil && ctx.Err() == nil && (errors.Is(err, io.ErrUnexpectedEOF) || isConnReset(err)) {
		return &LinkError{err}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Demux splits Docker's multiplexed stream: frames of an 8-byte header (stream, 0, 0, 0,
// big-endian length) and that many bytes. Stream 2 goes to stderr, any other to stdout.
// It returns nil at the end of r, and an error for a frame cut off.
func Demux(r io.Reader, stdout, stderr io.Writer) error {
	var h [8]byte
	for {
		if _, err := io.ReadFull(r, h[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(h[4:]))); err != nil {
			return err
		}
	}
}
