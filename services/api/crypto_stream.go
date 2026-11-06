// Encrypted objects in storage: backups and source archives are sealed as a stream
// of chunks under a key derived from their workspace's data key and their name.

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/hkdf"
)

// Encrypted objects: magic, a random salt, then 64KiB chunks, each AES-256-GCM under a
// key derived (HKDF) from the workspace key, the salt and the object's name. A chunk's
// nonce is its index and whether it's the last, so chunks can't be reordered, dropped
// or truncated without failing.
const (
	streamMagic = "TMENC1\n"
	chunkSize   = 64 << 10
)

// streamKey derives an object's key from its workspace's data key, its salt and its
// name (HKDF-SHA256).
func streamKey(dek, salt []byte, name string) ([]byte, error) {
	key := make([]byte, 32)
	_, err := io.ReadFull(hkdf.New(sha256.New, dek, salt, []byte("tarmac object "+name)), key)
	return key, err
}

// chunkNonce is chunk i's nonce: its index, and whether it's the last chunk.
func chunkNonce(i uint64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[3:11], i)
	if last {
		nonce[11] = 1
	}
	return nonce
}

// sealStream copies r to w encrypted for wsID, under the object name.
func (k *keyring) sealStream(ctx context.Context, wsID, name string, w io.Writer, r io.Reader) error {
	dek, err := k.dek(ctx, wsID)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	key, err := streamKey(dek, salt, name)
	if err != nil {
		return err
	}
	aead, err := gcmFor(key)
	if err != nil {
		return err
	}
	if _, err := w.Write(append([]byte(streamMagic), salt...)); err != nil {
		return err
	}
	br := bufio.NewReaderSize(r, chunkSize)
	buf := make([]byte, chunkSize)
	for i := uint64(0); ; i++ {
		n, err := io.ReadFull(br, buf)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return err
		}
		_, peekErr := br.Peek(1)
		last := peekErr != nil
		if _, err := w.Write(aead.Seal(nil, chunkNonce(i, last), buf[:n], nil)); err != nil {
			return err
		}
		if last {
			return nil
		}
	}
}

// openStream decrypts an object written by sealStream. Objects without the magic
// (stored before encryption) are returned as they are.
func (k *keyring) openStream(ctx context.Context, wsID, name string, r io.Reader) (io.Reader, error) {
	br := bufio.NewReaderSize(r, chunkSize+64)
	head, err := br.Peek(len(streamMagic))
	if err != nil || string(head) != streamMagic {
		return br, nil
	}
	br.Discard(len(streamMagic))
	salt := make([]byte, 16)
	if _, err := io.ReadFull(br, salt); err != nil {
		return nil, fmt.Errorf("encrypted object %s: %w", name, err)
	}
	dek, err := k.dek(ctx, wsID)
	if err != nil {
		return nil, err
	}
	key, err := streamKey(dek, salt, name)
	if err != nil {
		return nil, err
	}
	aead, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		buf := make([]byte, chunkSize+aead.Overhead())
		for i := uint64(0); ; i++ {
			n, err := io.ReadFull(br, buf)
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
				pw.CloseWithError(fmt.Errorf("encrypted object %s is truncated", name))
				return
			}
			_, peekErr := br.Peek(1)
			last := peekErr != nil
			plain, err := aead.Open(nil, chunkNonce(i, last), buf[:n], nil)
			if err != nil {
				pw.CloseWithError(fmt.Errorf("encrypted object %s: chunk %d doesn't decrypt (corrupt, truncated or another workspace's)", name, i))
				return
			}
			if _, err := pw.Write(plain); err != nil {
				return
			}
			if last {
				pw.Close()
				return
			}
		}
	}()
	return pr, nil
}

// putSealed encrypts a local file into bucket/key. It returns the plaintext size.
func (s *server) putSealed(ctx context.Context, wsID, bucket, key, path string) (int64, error) {
	in, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "sealed-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	err = s.keys.sealStream(ctx, wsID, bucket+"/"+key, tmp, in)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return 0, err
	}
	if _, err := s.store.putFile(ctx, bucket, key, tmp.Name()); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// getOpened reads bucket/key, decrypting it. The caller closes it.
func (s *server) getOpened(ctx context.Context, wsID, bucket, key string) (io.ReadCloser, error) {
	rc, err := s.store.get(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	r, err := s.keys.openStream(ctx, wsID, bucket+"/"+key, rc)
	if err != nil {
		rc.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{r, rc}, nil
}
