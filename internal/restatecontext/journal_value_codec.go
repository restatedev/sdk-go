package restatecontext

import (
	"fmt"

	"github.com/restatedev/sdk-go/encoding"
)

// encodeValue passes already serialized bytes through the journal value codec, if any.
func (restateCtx *ctx) encodeValue(data []byte) ([]byte, error) {
	if restateCtx.journalValueCodec == nil {
		return data, nil
	}
	return restateCtx.journalValueCodec.Encode(restateCtx, data)
}

// decodeValue passes bytes read from the journal through the journal value codec, if any.
func (restateCtx *ctx) decodeValue(data []byte) ([]byte, error) {
	if restateCtx.journalValueCodec == nil {
		return data, nil
	}
	return restateCtx.journalValueCodec.Decode(restateCtx, data)
}

// marshalValue serializes v, then applies the journal value codec.
func (restateCtx *ctx) marshalValue(codec encoding.Codec, v any) ([]byte, error) {
	data, err := encoding.Marshal(codec, v)
	if err != nil {
		return nil, err
	}
	data, err = restateCtx.encodeValue(data)
	if err != nil {
		return nil, fmt.Errorf("journal value codec failed to encode: %w", err)
	}
	return data, nil
}

// unmarshalValue applies the journal value codec, then deserializes the result into v.
func (restateCtx *ctx) unmarshalValue(codec encoding.Codec, data []byte, v any) error {
	data, err := restateCtx.decodeValue(data)
	if err != nil {
		return fmt.Errorf("journal value codec failed to decode: %w", err)
	}
	return encoding.Unmarshal(codec, data, v)
}
