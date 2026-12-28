package authentication

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"github.com/stackql-labs/omnisdk/public/principal"
)

// AuthenticateGRPC takes evidence from the server-side TLS connection and
// incoming metadata. The host selects the verifier, never the request.
func AuthenticateGRPC(ctx context.Context, verifier Authenticator) (principal.Identity, error) {
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil || verifier == nil {
		return nil, errors.New("missing gRPC authentication")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || !info.State.HandshakeComplete {
		return nil, errors.New("gRPC authentication requires TLS")
	}
	e := Evidence{TLS: &info.State}
	if values := metadata.ValueFromIncomingContext(ctx, "authorization"); len(values) > 0 {
		fields := strings.Fields(values[0])
		if len(values) != 1 || len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
			return nil, errors.New("invalid gRPC authorization metadata")
		}
		e.Token = fields[1]
	}
	return verifier.Authenticate(ctx, e)
}
