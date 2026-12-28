package iam_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/stackql-labs/omnisdk/public/authentication"
	"github.com/stackql-labs/omnisdk/public/authorization"
	"github.com/stackql-labs/omnisdk/public/iam"
	"github.com/stackql-labs/omnisdk/public/principal"
)

// The transport supplies a verified login via a key private to the host.
type verifiedLogin struct{}
type postgresHost struct{}

func (postgresHost) Authenticate(ctx context.Context, _ authentication.Evidence) (principal.Identity, error) {
	if ctx.Value(verifiedLogin{}) != "alice" {
		return nil, authorization.ErrDenied
	}
	return principal.NewIdentity("test", "alice")
}

func TestTransportParity(t *testing.T) {
	for _, mode := range []string{"postgres_scram", "mtls"} {
		t.Run(mode, func(t *testing.T) {
			cfg := iam.Config{Issuer: "test", Type: mode, Rules: []authorization.Rule{{Subject: "group:operators", Resource: "inventory", Action: "read"}}}
			var m iam.Manager
			var err error
			var evidence authentication.Evidence
			ctx := t.Context()
			if mode == "postgres_scram" {
				m, err = iam.NewExternal(cfg, directory{}, postgresHost{})
				ctx = context.WithValue(ctx, verifiedLogin{}, "alice")
			} else {
				pub, key, e := ed25519.GenerateKey(rand.Reader)
				if e != nil {
					t.Fatal(e)
				}
				cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"alice"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
				der, e := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
				if e != nil {
					t.Fatal(e)
				}
				peer, e := x509.ParseCertificate(der)
				if e != nil {
					t.Fatal(e)
				}
				cfg.ClientCAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
				cfg.CertificateIdentity = "dns_san"
				m, err = iam.New(cfg, directory{})
				evidence.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{peer}}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, err = m.Establish(t.Context(), authentication.Evidence{}, true); err == nil {
				t.Fatal("missing proof accepted")
			}
			for range 2 {
				session, run, stop, e := m.Establish(ctx, evidence, true)
				if e != nil {
					t.Fatal(e)
				}
				if session.Principal().ID() != "mapped" || authorization.Check(run, "inventory", "read") != nil || !errors.Is(authorization.Check(run, "inventory", "write"), authorization.ErrDenied) {
					t.Fatal("unexpected transport decision")
				}
				stop()
			}
		})
	}
}
