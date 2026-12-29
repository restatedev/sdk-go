package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/encoding"
	"golang.org/x/sync/singleflight"
)

const (
	prefix             = "RTv1\x00"
	ivLen              = 12
	tagLen             = 16
	maxWrappedLen      = 6144 // KMS Decrypt rejects longer ones
	rotateAfter        = 50_000_000
	rotationRetryDelay = 5 * time.Second
	kmsTimeout         = 30 * time.Second
)

var (
	errInvalidPrefix = errors.New("invalid stored ciphertext prefix")
	errInvalidLength = errors.New("invalid stored ciphertext length")
)

// kmsCodec encrypts journal values with AWS KMS envelope encryption.
//
// Each value is encrypted with AES-256-GCM under a data encryption key (DEK), which is itself encrypted ("wrapped") by
// a KMS key. One DEK encrypts many values and is replaced after 50M of them. Values are stored in the RTv1 format:
//
//	"RTv1\0" | wrapped DEK length (u16) | wrapped DEK | IV | ciphertext | auth tag
//
// Only DEKs wrapped with the configured KMS key are accepted. Automatic key rotation is fine, but values already
// written can't be read anymore after switching to another key, or pointing the alias to one.
type kmsCodec struct {
	kms   *kms.Client
	keyID string

	mu           sync.Mutex // guards the fields below
	dek          *dataKey
	count        uint64
	rotating     bool
	nextRotation time.Time

	unwrapped  sync.Map           // wrapped DEK (string) => cipher.AEAD
	unwrapping singleflight.Group // concurrent decodes of one DEK share a single KMS call
}

var _ encoding.JournalValueCodec = (*kmsCodec)(nil)

// dataKey is a DEK, ready to use and as wrapped by KMS.
type dataKey struct {
	aead    cipher.AEAD
	wrapped []byte
}

// newKMSCodec creates the codec and its first DEK.
func newKMSCodec(ctx context.Context, client *kms.Client, keyID string) (*kmsCodec, error) {
	c := &kmsCodec{kms: client, keyID: keyID}
	var err error
	if c.dek, err = c.generateDEK(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *kmsCodec) Encode(_ context.Context, data []byte) ([]byte, error) {
	dek := c.encryptingDEK()

	out := make([]byte, 0, len(prefix)+2+len(dek.wrapped)+len(data)+dek.aead.Overhead())
	out = append(out, prefix...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(dek.wrapped)))
	out = append(out, dek.wrapped...)
	// Appends the random IV, the ciphertext and the auth tag, as RTv1 stores them
	return dek.aead.Seal(out, nil, data, nil), nil
}

func (c *kmsCodec) Decode(ctx context.Context, data []byte) ([]byte, error) {
	rest, ok := bytes.CutPrefix(data, []byte(prefix))
	if !ok {
		return nil, errInvalidPrefix
	}
	if len(rest) < 2 {
		return nil, errInvalidLength
	}
	wrappedLen := int(binary.BigEndian.Uint16(rest))
	rest = rest[2:]
	if wrappedLen == 0 || wrappedLen > maxWrappedLen || len(rest) < wrappedLen+ivLen+tagLen {
		return nil, errInvalidLength
	}
	wrapped, sealed := rest[:wrappedLen], rest[wrappedLen:]

	aead, err := c.decryptingAEAD(ctx, wrapped)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nil, sealed, nil)
}

// encryptingDEK returns the current DEK, and starts replacing it once it has encrypted enough values.
func (c *kmsCodec) encryptingDEK() *dataKey {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count++
	if c.count > rotateAfter && !c.rotating && !time.Now().Before(c.nextRotation) {
		c.rotating = true
		go c.rotate()
	}
	return c.dek
}

// rotate replaces the encrypting DEK. Until it's done, or if it fails, values are encrypted with the old one.
func (c *kmsCodec) rotate() {
	ctx, cancel := context.WithTimeout(context.Background(), kmsTimeout)
	defer cancel()
	dek, err := c.generateDEK(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.rotating = false
	if err != nil {
		c.nextRotation = time.Now().Add(rotationRetryDelay)
		slog.Error("Failed to rotate DEK, still using the old one", "error", err)
		return
	}
	c.dek, c.count = dek, 0
}

func (c *kmsCodec) generateDEK(ctx context.Context) (*dataKey, error) {
	res, err := c.kms.GenerateDataKey(ctx, &kms.GenerateDataKeyInput{
		KeyId:   &c.keyID,
		KeySpec: types.DataKeySpecAes256,
	})
	if err != nil {
		return nil, fmt.Errorf("generate DEK: %w", err)
	}
	if len(res.CiphertextBlob) > maxWrappedLen {
		return nil, errors.New("wrapped DEK is too long")
	}
	aead, err := newAEAD(res.Plaintext)
	if err != nil {
		return nil, err
	}
	// Values encrypted by this process are decrypted without calling KMS
	c.unwrapped.Store(string(res.CiphertextBlob), aead)
	slog.Info("Created encrypting DEK", "kmsKey", c.keyID)
	return &dataKey{aead: aead, wrapped: res.CiphertextBlob}, nil
}

// decryptingAEAD unwraps a DEK, from the cache or with KMS. Failures are not cached.
func (c *kmsCodec) decryptingAEAD(ctx context.Context, wrapped []byte) (cipher.AEAD, error) {
	key := string(wrapped)
	if aead, ok := c.unwrapped.Load(key); ok {
		return aead.(cipher.AEAD), nil
	}
	// The call is shared, so it must not be canceled along with the invocation that happened to start it
	call := c.unwrapping.DoChan(key, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), kmsTimeout)
		defer cancel()
		// Without KeyId, KMS would try whichever key the DEK claims to be wrapped with, including keys of other accounts
		res, err := c.kms.Decrypt(ctx, &kms.DecryptInput{CiphertextBlob: []byte(key), KeyId: &c.keyID})
		if err != nil {
			// Errors are sent to Restate in plaintext, and the ones from AWS can contain account IDs and ARNs
			slog.Error("Failed to unwrap DEK", "error", err)
			var invalid *types.InvalidCiphertextException
			var otherKey *types.IncorrectKeyException
			if errors.As(err, &invalid) || errors.As(err, &otherKey) {
				return nil, errors.New("invalid wrapped DEK, or wrapped with another KMS key")
			}
			// KMS is unavailable or misconfigured: retry, rather than failing the invocation for good
			return nil, restate.RetryableErrorf("failed to unwrap DEK with KMS, see the logs for the cause")
		}
		aead, err := newAEAD(res.Plaintext)
		if err != nil {
			return nil, err
		}
		c.unwrapped.Store(key, aead)
		slog.Info("Loaded decrypting DEK")
		return aead, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-call:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(cipher.AEAD), nil
	}
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	// Generates a random IV for each value, and stores it before the ciphertext
	return cipher.NewGCMWithRandomNonce(block)
}
