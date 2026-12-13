package executors

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// VideoDecoder receives only actor-authorized bytes. A diagnostic is safe for model input.
type VideoDecoder interface {
	Decode(context.Context, []byte, protocol.VideoRequest, bool) protocol.VideoResult
}
