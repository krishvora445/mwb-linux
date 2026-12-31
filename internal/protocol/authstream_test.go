package protocol

import (
	"bytes"
	"io"
	"net"
	"testing"
)

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

func TestAuthenticatedStreamRoundTrip(t *testing.T) {
	clientRaw, serverRaw := tcpPair(t)

	const key = "TestPairingKey1234"
	serverErr := make(chan error, 1)
	var serverStream *AuthenticatedStream

	go func() {
		var err error
		serverStream, err = OpenAuthenticatedStream(serverRaw, false, false, key)
		serverErr <- err
	}()

	clientStream, err := OpenAuthenticatedStream(clientRaw, true, false, key)
	if err != nil {
		t.Fatalf("client OpenAuthenticatedStream: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server OpenAuthenticatedStream: %v", err)
	}

	msg := bytes.Repeat([]byte("hello-mwb-gcm!"), 2000) // spans multiple records (>16KB)
	go func() {
		_, _ = clientStream.Write(msg)
		_ = clientStream.CompleteWriting()
	}()

	got, err := io.ReadAll(serverStream)
	if err != nil {
		t.Fatalf("server ReadAll: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(msg))
	}
}

func TestAuthenticatedStreamRejectsWrongKey(t *testing.T) {
	clientRaw, serverRaw := tcpPair(t)

	serverErr := make(chan error, 1)
	go func() {
		_, err := OpenAuthenticatedStream(serverRaw, false, false, "ServerKey1234567")
		serverErr <- err
	}()

	_, clientErr := OpenAuthenticatedStream(clientRaw, true, false, "ClientKey1234567")
	if clientErr == nil {
		t.Fatal("expected client error with mismatched key")
	}
	if err := <-serverErr; err == nil {
		t.Fatal("expected server error with mismatched key")
	}
}
