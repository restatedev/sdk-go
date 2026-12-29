package restatecontext

import (
	"github.com/restatedev/sdk-go/encoding"
	"github.com/restatedev/sdk-go/internal"
	"github.com/restatedev/sdk-go/internal/options"
)

// Handler is implemented by all Restate handlers
type Handler interface {
	GetOptions() *options.HandlerOptions
	InputPayload() *encoding.InputPayload
	OutputPayload() *encoding.OutputPayload
	HandlerType() *internal.ServiceHandlerType
	Call(ctx Context, request []byte) (output []byte, err error)
}

// TakesNoInput reports whether payload describes a handler taking no input, such as [encoding.Void]: a body is neither
// required nor given a content type.
func TakesNoInput(payload *encoding.InputPayload) bool {
	return payload != nil && !payload.Required && payload.ContentType == nil
}
