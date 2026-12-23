package main

import (
	"bytes"
	"testing"
)

func TestAESGCMCodec(t *testing.T) {
	codec, err := newAESGCMCodec(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}

	for _, plaintext := range []string{"", `"secret"`} {
		encoded, err := codec.Encode(t.Context(), []byte(plaintext))
		if err != nil {
			t.Fatal(err)
		}
		if plaintext != "" && bytes.Contains(encoded, []byte(plaintext)) {
			t.Fatal("encoded value contains the plaintext")
		}
		decoded, err := codec.Decode(t.Context(), encoded)
		if err != nil {
			t.Fatal(err)
		}
		if string(decoded) != plaintext {
			t.Fatalf("expected %q, got %q", plaintext, decoded)
		}

		encoded[len(encoded)-1] ^= 1
		if _, err := codec.Decode(t.Context(), encoded); err == nil {
			t.Fatal("expected tampered value to be rejected")
		}
	}

	for _, invalid := range [][]byte{nil, {formatVersion}, []byte(`"plaintext"`)} {
		if _, err := codec.Decode(t.Context(), invalid); err == nil {
			t.Fatalf("expected %q to be rejected", invalid)
		}
	}
}
