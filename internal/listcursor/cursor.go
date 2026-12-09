// Package listcursor authenticates and seals proxy pagination cursors.
package listcursor

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
)

const Lifetime = 2 * time.Minute

const payloadSize = 8 + 4 + 32

type Codec struct {
	aead cipher.AEAD
}

func New() (Codec, error) {
	key := make([]byte, 32)
	rand.Read(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return Codec{}, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return Codec{aead: aead}, err
}

func (c Codec) Seal(binding []byte, now time.Time, offset uint32, fingerprint [32]byte) string {
	var payload [payloadSize]byte
	binary.BigEndian.PutUint64(payload[:8], uint64(now.Add(Lifetime).UnixMilli()))
	binary.BigEndian.PutUint32(payload[8:12], offset)
	copy(payload[12:], fingerprint[:])
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(nil, nil, payload[:], binding))
}

func (c Codec) Open(token string, binding []byte, now time.Time) (uint32, [32]byte, error) {
	var fingerprint [32]byte
	size := payloadSize + c.aead.Overhead()
	invalid := errors.New("cursor MCP inválido o caducado")
	if len(token) != base64.RawURLEncoding.EncodedLen(size) {
		return 0, fingerprint, invalid
	}
	wire, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return 0, fingerprint, invalid
	}
	payload, err := c.aead.Open(nil, nil, wire, binding)
	if err != nil || now.UnixMilli() >= int64(binary.BigEndian.Uint64(payload[:8])) {
		return 0, fingerprint, invalid
	}
	copy(fingerprint[:], payload[12:])
	return binary.BigEndian.Uint32(payload[8:12]), fingerprint, nil
}
