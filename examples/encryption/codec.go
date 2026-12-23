package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"

	"github.com/restatedev/sdk-go/encoding"
)

// aesGCMCodec is an [encoding.JournalValueCodec] encrypting values with AES-GCM and a single static key.
//
// This is a minimal example. For production, consider at least:
//   - Key rotation: store a key identifier next to the ciphertext, and keep old keys around for as long as there are
//     journals and state encrypted with them.
//   - Envelope encryption with a KMS, see https://github.com/restatedev/journal-encryption for a TypeScript example.
//   - Migration of existing services: this codec rejects values that are not encrypted. See
//     [encoding.JournalValueCodec] for how to enable encryption on services that are already in use.
//   - The limit on random nonces: don't encrypt more than 2^32 values with the same key.
type aesGCMCodec struct {
	aead cipher.AEAD
}

var _ encoding.JournalValueCodec = (*aesGCMCodec)(nil)

// formatVersion is prepended to all the encrypted values, to allow changing the format later on.
const formatVersion = 1

func newAESGCMCodec(key []byte) (*aesGCMCodec, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	// Generates a random nonce for each value, and prepends it to the ciphertext
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &aesGCMCodec{aead: aead}, nil
}

func (c *aesGCMCodec) Encode(_ context.Context, data []byte) ([]byte, error) {
	return c.aead.Seal([]byte{formatVersion}, nil, data, nil), nil
}

func (c *aesGCMCodec) Decode(_ context.Context, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("value is not encrypted")
	}
	if data[0] != formatVersion {
		return nil, fmt.Errorf("unknown encryption format %d", data[0])
	}
	return c.aead.Open(nil, nil, data[1:], nil)
}
