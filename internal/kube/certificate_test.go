package kube_test

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/internal/kube"
)

const endpointHost = "windsor-controller.test.svc.cluster.local"

type certificateFixture struct {
	*testing.T
	namespace string
}

func (f certificateFixture) open(now time.Time) *kube.Certificate {
	return kube.NewCertificate(openClient(f.T), kube.CertificateOptions{
		Namespace: f.namespace, Host: endpointHost, Secret: "tls", ConfigMap: "ca",
		Now: func() time.Time { return now },
	})
}

// load returns the certificate that c serves after it is loaded.
func (f certificateFixture) load(c *kube.Certificate) *tls.Certificate {
	f.Helper()
	if err := c.Load(f.Context()); err != nil {
		f.Fatal(err)
	}
	pair, err := c.Get(nil)
	if err != nil {
		f.Fatal(err)
	}
	return pair
}

func (f certificateFixture) meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: f.namespace, Name: name}
}

func (f certificateFixture) authority() string {
	f.Helper()
	var config corev1.ConfigMap
	if err := k8s.Get(f.Context(), client.ObjectKey{Namespace: f.namespace, Name: "ca"}, &config); err != nil {
		f.Fatal(err)
	}
	for key, value := range config.Data {
		if key != "ca.crt" || strings.Contains(value, "PRIVATE") {
			f.Errorf("the ConfigMap has the key %s, or a private key in it", key)
		}
	}
	return config.Data["ca.crt"]
}

// dial makes a connection to a server with the certificate, and trusts only the
// authority in the ConfigMap.
func (f certificateFixture) dial(c *kube.Certificate) error {
	f.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: c.Get, MinVersion: tls.VersionTLS13})
	if err != nil {
		f.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		if conn, err := listener.Accept(); err == nil {
			_, _ = io.WriteString(conn, "ok")
			_ = conn.Close()
		}
	}()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(f.authority()))
	dialer := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		Config:    &tls.Config{RootCAs: pool, ServerName: endpointHost, MinVersion: tls.VersionTLS13},
	}
	conn, err := dialer.DialContext(f.Context(), "tcp", listener.Addr().String())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = io.ReadAll(conn)
	return err
}

func TestCertificateSurvivesRestart(t *testing.T) {
	t.Parallel()
	f := certificateFixture{t, newNamespace(t)}
	now := time.Now()
	c := f.open(now)
	if err := c.Ready(nil); err == nil {
		t.Error("the certificate is ready before it is loaded")
	}

	first := f.load(c)
	if err := c.Ready(nil); err != nil {
		t.Error(err)
	}
	if err := f.dial(c); err != nil {
		t.Errorf("a runner does not trust the endpoint: %v", err)
	}
	if second := f.load(f.open(now)); !second.Leaf.Equal(first.Leaf) {
		t.Error("a new pod of the controller serves another certificate")
	}
}

func TestCertificateOfPodsThatStartTogether(t *testing.T) {
	t.Parallel()
	f := certificateFixture{t, newNamespace(t)}
	var group sync.WaitGroup
	pairs := make([]*tls.Certificate, 4)
	errs := make([]error, len(pairs))
	for i := range pairs {
		c := f.open(time.Now())
		group.Go(func() {
			if errs[i] = c.Load(t.Context()); errs[i] == nil {
				pairs[i], errs[i] = c.Get(nil)
			}
		})
	}
	group.Wait()

	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	for _, pair := range pairs[1:] {
		if !pair.Leaf.Equal(pairs[0].Leaf) {
			t.Error("two pods serve different certificates")
		}
	}
}

func TestCertificateIsRepaired(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// harm changes the stored objects.
		harm func(f certificateFixture) error
		// later is how much time passes.
		later time.Duration
		same  bool
	}{
		{"ConfigMap deleted", func(f certificateFixture) error {
			return k8s.Delete(f.Context(), &corev1.ConfigMap{ObjectMeta: f.meta("ca")})
		}, 0, true},
		{"ConfigMap changed", func(f certificateFixture) error {
			return k8s.Update(f.Context(), &corev1.ConfigMap{ObjectMeta: f.meta("ca"), Data: map[string]string{"ca.crt": "other"}})
		}, 0, true},
		{"Secret deleted", func(f certificateFixture) error {
			return k8s.Delete(f.Context(), &corev1.Secret{ObjectMeta: f.meta("tls")})
		}, 0, false},
		{"Secret changed", func(f certificateFixture) error {
			return k8s.Update(f.Context(), &corev1.Secret{
				ObjectMeta: f.meta("tls"), Type: corev1.SecretTypeTLS,
				Data: map[string][]byte{"tls.crt": []byte("no certificate"), "tls.key": []byte("no key")},
			})
		}, 0, false},
		{"long before the end", nil, 200 * 24 * time.Hour, true},
		{"near the end", nil, 300 * 24 * time.Hour, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := certificateFixture{t, newNamespace(t)}
			now := time.Now()
			first := f.load(f.open(now))
			if tt.harm != nil {
				if err := tt.harm(f); err != nil {
					t.Fatal(err)
				}
			}

			c := f.open(now.Add(tt.later))
			second := f.load(c)

			if same := second.Leaf.Equal(first.Leaf); same != tt.same {
				t.Errorf("the certificate is the same: %t, want %t", same, tt.same)
			}
			if tt.later == 0 {
				if err := f.dial(c); err != nil {
					t.Errorf("a runner does not trust the endpoint: %v", err)
				}
			}
		})
	}
}
