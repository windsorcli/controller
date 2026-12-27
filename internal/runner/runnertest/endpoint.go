// Package runnertest runs the runner program as a process, against the endpoint
// of the controller on a local port. Only a test may import it.
package runnertest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/exchange"
)

// Endpoint is the endpoint of a controller that a test can stop and start.
type Endpoint struct {
	// URL is the address. It stays the same after a restart.
	URL string
	// CAFile has the certificate that signed the one of the endpoint.
	CAFile string

	t           testing.TB
	certificate tls.Certificate
	address     string
	stop        func()

	mu           sync.Mutex
	exchange     engine.Exchange
	refs         map[string]engine.CommandRef
	loseInputs   int
	loseOutcomes int
	inputs       int
	outcomes     int
}

// NewEndpoint starts an endpoint, which stops at the end of the test.
func NewEndpoint(t testing.TB, e engine.Exchange) *Endpoint {
	t.Helper()
	p := &Endpoint{t: t, exchange: e, address: "127.0.0.1:0", refs: map[string]engine.CommandRef{}}
	p.sign()
	p.Start()
	t.Cleanup(p.Stop)
	return p
}

// Use replaces the exchange behind the endpoint, as a restart of the controller
// does.
func (p *Endpoint) Use(e engine.Exchange) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exchange = e
}

// Start makes the endpoint listen.
func (p *Endpoint) Start() {
	p.t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", p.address)
	if err != nil {
		p.t.Fatal(err)
	}
	p.address = listener.Addr().String()
	p.URL = "https://" + p.address
	server := exchange.NewServer(exchange.ServerOptions{
		Exchange:      p,
		Authenticator: p,
		Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &p.certificate, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(ctx, listener) }()
	p.stop = func() {
		cancel()
		if err := <-ended; err != nil {
			p.t.Errorf("the endpoint ended: %v", err)
		}
	}
}

// Stop ends the endpoint after its open requests. A second call does nothing.
func (p *Endpoint) Stop() {
	if p.stop != nil {
		p.stop()
		p.stop = nil
	}
}

// Token makes the token belong to the command.
func (p *Endpoint) Token(token string, ref engine.CommandRef) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refs[token] = ref
}

// Revoke makes the token belong to no command.
func (p *Endpoint) Revoke(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.refs, token)
}

// LoseInput makes the next answers to an input request get lost, after the
// exchange handled the request.
func (p *Endpoint) LoseInput(count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loseInputs = count
}

// LoseOutcome makes the next answers to an outcome get lost, after the exchange
// handled the outcome.
func (p *Endpoint) LoseOutcome(count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loseOutcomes = count
}

// Requests returns the number of input and outcome requests of valid senders.
func (p *Endpoint) Requests() (inputs, outcomes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inputs, p.outcomes
}

// Authenticate implements [exchange.Authenticator].
func (p *Endpoint) Authenticate(_ context.Context, token string) (engine.CommandRef, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ref, ok := p.refs[token]
	if !ok {
		return engine.CommandRef{}, fmt.Errorf("the token is unknown: %w", engine.ErrRefused)
	}
	return ref, nil
}

// Input implements [engine.Exchange].
func (p *Endpoint) Input(ctx context.Context, c engine.CommandRef) (engine.Input, error) {
	p.mu.Lock()
	p.inputs++
	lose := p.loseInputs > 0
	if lose {
		p.loseInputs--
	}
	next := p.exchange
	p.mu.Unlock()
	input, err := next.Input(ctx, c)
	if lose {
		panic(http.ErrAbortHandler)
	}
	return input, err
}

// Outcome implements [engine.Exchange].
func (p *Endpoint) Outcome(ctx context.Context, c engine.CommandRef, report engine.Report) error {
	p.mu.Lock()
	p.outcomes++
	lose := p.loseOutcomes > 0
	if lose {
		p.loseOutcomes--
	}
	next := p.exchange
	p.mu.Unlock()
	err := next.Outcome(ctx, c, report)
	if lose {
		panic(http.ErrAbortHandler)
	}
	return err
}

// sign makes a certificate that signs itself.
func (p *Endpoint) sign() {
	p.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "windsor-controller"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		p.t.Fatal(err)
	}
	p.certificate = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	p.CAFile = filepath.Join(p.t.TempDir(), "ca.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(p.CAFile, data, 0o600); err != nil {
		p.t.Fatal(err)
	}
}
