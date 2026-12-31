// internal/protocol/authstream.go
package protocol

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"golang.org/x/crypto/pbkdf2"
)

const (
	authChallengeSize   = 32
	authHelloSize       = 4 + 2 + authChallengeSize // "MWB\x01" + isClipboard + isClient + 32B challenge
	authKeySize         = 32
	authTagSize         = 16
	authHeaderSize      = 2
	authMaxPayload      = 16 * 1024
	authKDFSize         = authKeySize * 2
	authPBKDF2Iter      = 100000
	authProtocolVersion = "MWB\x01"
)

var (
	// AuthProtocolPrefix is the 4-byte wire magic sent by PowerToys MWB
	// AuthenticatedStream (AES-256-GCM) peers.
	AuthProtocolPrefix = []byte(authProtocolVersion)

	errRecordLimit = errors.New("authenticated stream reached record limit")
)

// AuthenticatedStream implements PowerToys Mouse Without Borders' MWB\x01
// AES-256-GCM framed stream (AuthenticatedStream.cs).
type AuthenticatedStream struct {
	transport io.ReadWriter
	writer    cipher.AEAD
	reader    cipher.AEAD

	sendMu        sync.Mutex
	sendSeq       uint32
	writeComplete bool

	recvMu       sync.Mutex
	recvSeq      uint32
	readBuf      []byte
	readOff      int
	readComplete bool
}

// OpenAuthenticatedStream performs the MWB\x01 hello exchange, derives
// directional AES-256-GCM keys via PBKDF2-SHA512 over the ordered transcript,
// and verifies the empty confirmation record (sequence 0) in both directions.
func OpenAuthenticatedStream(transport io.ReadWriter, isClient, isClipboard bool, pairingKey string) (*AuthenticatedStream, error) {
	if pairingKey == "" {
		return nil, errors.New("pairing key is required")
	}

	var transcript [authHelloSize * 2]byte
	var local, remote []byte
	if isClient {
		local = transcript[:authHelloSize]
		remote = transcript[authHelloSize:]
	} else {
		local = transcript[authHelloSize:]
		remote = transcript[:authHelloSize]
	}

	copy(local[:4], AuthProtocolPrefix)
	if isClipboard {
		local[4] = 1
	} else {
		local[4] = 0
	}
	if isClient {
		local[5] = 1
	} else {
		local[5] = 0
	}
	if _, err := rand.Read(local[6:]); err != nil {
		return nil, fmt.Errorf("generate hello challenge: %w", err)
	}

	if _, err := transport.Write(local); err != nil {
		return nil, fmt.Errorf("write hello: %w", err)
	}
	if _, err := io.ReadFull(transport, remote); err != nil {
		return nil, fmt.Errorf("read peer hello: %w", err)
	}
	if !bytes.Equal(remote[:4], AuthProtocolPrefix) {
		return nil, fmt.Errorf("unsupported MWB protocol header: %x", remote[:4])
	}
	wantRole := byte(0)
	if !isClient {
		wantRole = 1
	}
	if remote[4] != local[4] || remote[5] != wantRole {
		return nil, fmt.Errorf("peer channel/role mismatch: got (%d,%d), want (%d,%d)",
			remote[4], remote[5], local[4], wantRole)
	}

	keys := pbkdf2.Key([]byte(pairingKey), transcript[:], authPBKDF2Iter, authKDFSize, sha512.New)
	defer clear(keys)

	var sendKey, recvKey []byte
	if isClient {
		sendKey = keys[:authKeySize]
		recvKey = keys[authKeySize:]
	} else {
		sendKey = keys[authKeySize:]
		recvKey = keys[:authKeySize]
	}

	sendBlock, err := aes.NewCipher(sendKey)
	if err != nil {
		return nil, fmt.Errorf("send cipher: %w", err)
	}
	sendAEAD, err := cipher.NewGCM(sendBlock)
	if err != nil {
		return nil, fmt.Errorf("send GCM: %w", err)
	}

	recvBlock, err := aes.NewCipher(recvKey)
	if err != nil {
		return nil, fmt.Errorf("recv cipher: %w", err)
	}
	recvAEAD, err := cipher.NewGCM(recvBlock)
	if err != nil {
		return nil, fmt.Errorf("recv GCM: %w", err)
	}

	s := &AuthenticatedStream{
		transport: transport,
		writer:    sendAEAD,
		reader:    recvAEAD,
	}

	// Record zero confirms possession of each directional key before exposing
	// the application stream.
	if err := s.writeRecord(nil); err != nil {
		return nil, fmt.Errorf("write confirmation record: %w", err)
	}
	confirm, err := s.readRecord()
	if err != nil {
		return nil, fmt.Errorf("verify confirmation record: %w", err)
	}
	if len(confirm) != 0 {
		return nil, fmt.Errorf("expected empty confirmation record, got %d bytes", len(confirm))
	}

	return s, nil
}

func nextNonce(seq *uint32) ([12]byte, error) {
	var nonce [12]byte
	if *seq == math.MaxUint32 {
		return nonce, errRecordLimit
	}
	binary.BigEndian.PutUint32(nonce[8:], *seq)
	*seq++
	return nonce, nil
}

func (s *AuthenticatedStream) writeRecord(data []byte) error {
	nonce, err := nextNonce(&s.sendSeq)
	if err != nil {
		return err
	}
	record := make([]byte, authHeaderSize, authHeaderSize+len(data)+authTagSize)
	binary.BigEndian.PutUint16(record[:authHeaderSize], uint16(len(data)))
	record = s.writer.Seal(record, nonce[:], data, record[:authHeaderSize])
	_, err = s.transport.Write(record)
	return err
}

func (s *AuthenticatedStream) readRecord() ([]byte, error) {
	var header [authHeaderSize]byte
	if _, err := io.ReadFull(s.transport, header[:]); err != nil {
		return nil, err
	}
	length := int(binary.BigEndian.Uint16(header[:]))
	if length > authMaxPayload {
		return nil, fmt.Errorf("unexpected record length %d", length)
	}
	payload := make([]byte, length+authTagSize)
	if _, err := io.ReadFull(s.transport, payload); err != nil {
		return nil, err
	}
	nonce, err := nextNonce(&s.recvSeq)
	if err != nil {
		return nil, err
	}
	plaintext, err := s.reader.Open(nil, nonce[:], payload, header[:])
	if err != nil {
		return nil, fmt.Errorf("record authentication failed: %w", err)
	}
	return plaintext, nil
}

// Write encrypts and frames p into one or more authenticated GCM records.
func (s *AuthenticatedStream) Write(p []byte) (int, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.writeComplete {
		return 0, errors.New("authenticated stream write already completed")
	}
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > authMaxPayload {
			n = authMaxPayload
		}
		if err := s.writeRecord(p[:n]); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// CompleteWriting sends the zero-length authenticated EOF record.
func (s *AuthenticatedStream) CompleteWriting() error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.writeComplete {
		return nil
	}
	if err := s.writeRecord(nil); err != nil {
		return err
	}
	s.writeComplete = true
	return nil
}

// Read decrypts and returns plaintext bytes from the stream. A zero-length
// authenticated record signals clean EOF.
func (s *AuthenticatedStream) Read(p []byte) (int, error) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	if s.readComplete {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if s.readOff >= len(s.readBuf) {
		rec, err := s.readRecord()
		if err != nil {
			return 0, err
		}
		if len(rec) == 0 {
			s.readComplete = true
			return 0, io.EOF
		}
		s.readBuf = rec
		s.readOff = 0
	}
	n := copy(p, s.readBuf[s.readOff:])
	s.readOff += n
	return n, nil
}
