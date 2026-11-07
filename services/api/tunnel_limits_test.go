package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// TestShellLimitsFairShare checks that once three quarters of the host's places are
// taken, a workspace already holding its fair share can't take more, while one using
// few still can.
func TestShellLimitsFairShare(t *testing.T) {
	l := newShellLimits("shells", func() int64 { return 100 }, func() int64 { return 20 }, func() int64 { return 16 })
	for i := range 12 { // 3 workspaces × 4: three quarters of 16
		if _, err := l.take("u"+string(rune('a'+i)), "ws"+string(rune('a'+i%3))); err != nil {
			t.Fatalf("take %d: %v", i, err)
		}
	}
	if _, err := l.take("busy", "wsa"); err == nil {
		t.Error("a busy workspace took one of the last places")
	}
	if _, err := l.take("light", "wsz"); err != nil {
		t.Errorf("a workspace using none was refused: %v", err)
	}
}

// TestCommandsApartFromShells checks plain commands don't use up terminal places.
func TestCommandsApartFromShells(t *testing.T) {
	if commands == shells || commandsMax() <= shellsMax() {
		t.Errorf("commands share the shells' cap (%d, %d)", commandsMax(), shellsMax())
	}
}

// TestPipeTunnelEnds checks a tunnel ends when idle, at its time limit, when its
// client stops reading, and when the caller's access is revoked.
func TestPipeTunnelEnds(t *testing.T) {
	run := func(idle, limit time.Duration, live context.Context, act func(client, db net.Conn)) time.Duration {
		client, clientEnd := net.Pipe()
		db, dbEnd := net.Pipe()
		defer client.Close()
		defer db.Close()
		start := time.Now()
		done := make(chan struct{})
		go func() {
			pipeTunnel(live, clientEnd, clientEnd, dbEnd, idle, limit)
			clientEnd.Close()
			dbEnd.Close()
			close(done)
		}()
		if act != nil {
			go act(client, db)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("the tunnel never ended")
		}
		return time.Since(start)
	}
	bg := context.Background()
	if d := run(100*time.Millisecond, time.Hour, bg, nil); d > time.Second {
		t.Errorf("idle: ended after %s", d)
	}
	busy := func(client, db net.Conn) { // keeps sending, and reads what comes back
		go func() {
			b := make([]byte, 64)
			for {
				if _, err := client.Read(b); err != nil {
					return
				}
			}
		}()
		for {
			if _, err := db.Write([]byte(strings.Repeat("x", 10))); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if d := run(time.Hour, 200*time.Millisecond, bg, busy); d > time.Second {
		t.Errorf("time limit: ended after %s", d)
	}
	stalled := func(client, db net.Conn) { db.Write([]byte("for a client that never reads")) }
	if d := run(150*time.Millisecond, time.Hour, bg, stalled); d > time.Second {
		t.Errorf("stalled client: ended after %s", d)
	}
	revoked, cancel := context.WithCancel(bg)
	time.AfterFunc(100*time.Millisecond, cancel)
	if d := run(time.Hour, time.Hour, revoked, nil); d > time.Second {
		t.Errorf("revoked: ended after %s", d)
	}
}
