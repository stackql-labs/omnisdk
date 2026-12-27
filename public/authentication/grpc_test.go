package authentication_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	pb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/stackql-labs/omnisdk/public/authentication"
	"github.com/stackql-labs/omnisdk/public/authorization"
	"github.com/stackql-labs/omnisdk/public/principal"
)

func TestGRPCVerifiedCaller(t *testing.T) {
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	roots := x509.NewCertPool()
	roots.AddCert(cert.Certificate())
	token := rand.Text()
	digest := sha256.Sum256([]byte(token))
	verify, err := authentication.NewBearer("host", []authentication.Token{{Subject: "reader", Digest: digest[:]}})
	if err != nil {
		t.Fatal(err)
	}
	directory, err := principal.NewMemoryDirectoryFromBytes([]byte(`{"principals":[{"id":"reader","identities":[{"issuer":"host","subject":"reader"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := authorization.NewCasbin([]authorization.Rule{{Subject: "user:reader", Resource: "health", Action: "check"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert.TLS.Certificates[0])), grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		id, err := authentication.AuthenticateGRPC(ctx, verify)
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "denied")
		}
		session, err := authorization.NewSession(ctx, id, directory, policy)
		if err != nil || authorization.Check(session.Context(ctx), "health", "check") != nil {
			return nil, status.Error(codes.PermissionDenied, "denied")
		}
		return next(session.Context(ctx), req)
	}))
	pb.RegisterHealthServer(srv, health.NewServer())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()
	client, err := grpc.NewClient("passthrough:///"+ln.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots})))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		metadata []string
		want     codes.Code
	}{
		{[]string{"subject", "reader"}, codes.Unauthenticated},
		{[]string{"authorization", "Bearer invalid"}, codes.Unauthenticated},
		{[]string{"authorization", "Bearer " + token, "authorization", "Bearer " + token}, codes.Unauthenticated},
		{[]string{"authorization", "Bearer " + token}, codes.OK},
	} {
		_, err = pb.NewHealthClient(client).Check(metadata.AppendToOutgoingContext(ctx, tc.metadata...), &pb.HealthCheckRequest{})
		if status.Code(err) != tc.want {
			t.Fatalf("status %v, want %v", status.Code(err), tc.want)
		}
	}
}
