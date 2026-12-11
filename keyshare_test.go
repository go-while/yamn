package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

// TestDownloadX25519KeyShare checks that a download's first ClientHello
// carries an X25519 key share: some servers (echolot.virebent.art) refuse
// one with only X25519MLKEM768 and P-384, Go 1.27.5's default.
func TestDownloadX25519KeyShare(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hello := make(chan []byte, 1)
	go func() {
		var b []byte
		defer func() { hello <- b }()
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		hdr := make([]byte, 5) // TLS record: type, version, length
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		b = make([]byte, binary.BigEndian.Uint16(hdr[3:]))
		io.ReadFull(c, b)
	}()
	// Fails, as the server never answers; only the hello matters.
	download("https://"+ln.Addr().String()+"/pubring.mix", 1024)
	b := <-hello
	// A key share entry is its group and the key's length: X25519 0x001d
	// with 32 bytes, P-384 0x0018 with 97.
	x25519, p384 := []byte{0x00, 0x1d, 0x00, 0x20}, []byte{0x00, 0x18, 0x00, 0x61}
	if !bytes.Contains(b, x25519) || bytes.Contains(b, p384) {
		t.Errorf("ClientHello (%d bytes): X25519 share %v, P-384 share %v; want X25519 and not P-384",
			len(b), bytes.Contains(b, x25519), bytes.Contains(b, p384))
	}
}
