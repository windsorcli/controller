package kube

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/internal/engine"
)

const (
	certificateLifetime = 365 * 24 * time.Hour
	// renewBefore is how long before its end a certificate is replaced.
	renewBefore = 90 * 24 * time.Hour
	// certificateInterval is how often the controller compares the two objects
	// with the certificate it serves.
	certificateInterval = time.Minute
	certificateRetry    = 2 * time.Second
)

// CertificateOptions are the settings of a [Certificate].
type CertificateOptions struct {
	Namespace string
	// Host is the DNS name by which a Job reaches the controller.
	Host string
	// Secret has the certificate and its private key. No Job mounts it.
	Secret string
	// ConfigMap has only the certificate, and each Job mounts it.
	ConfigMap string
	// Now returns the present time. The default is [time.Now].
	Now func() time.Time
	// Log gets each error. The default discards them.
	Log *slog.Logger
}

// Certificate is the self-signed certificate of the endpoint for the runners. It
// is in a Secret, so every pod of the controller serves the same one and a Job
// that is already running trusts a new pod. When the certificate changes, a
// runner sends its request again until the kubelet has updated the file in its
// pod.
type Certificate struct {
	client  client.Client
	options CertificateOptions
	current atomic.Pointer[tls.Certificate]
}

// NewCertificate returns a certificate that is not loaded yet. The client MUST
// read from the API server, so that the controller needs no right to list
// Secrets.
func NewCertificate(c client.Client, o CertificateOptions) *Certificate {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Certificate{client: c, options: o}
}

// Get returns the certificate for a connection. It is for
// [tls.Config.GetCertificate].
func (c *Certificate) Get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if current := c.current.Load(); current != nil {
		return current, nil
	}
	return nil, errors.New("the certificate is not loaded yet")
}

// Ready returns an error until the certificate is loaded. It is a check for a
// readiness probe.
func (c *Certificate) Ready(*http.Request) error {
	_, err := c.Get(nil)
	return err
}

// NeedLeaderElection is false, because each pod of the controller serves the
// endpoint.
func (c *Certificate) NeedLeaderElection() bool { return false }

// Start loads the certificate, and makes it again when somebody deletes it or
// when it ends soon. It returns when ctx ends.
func (c *Certificate) Start(ctx context.Context) error {
	for {
		wait := certificateInterval
		if err := c.Load(ctx); err != nil && ctx.Err() == nil {
			c.options.Log.ErrorContext(ctx, "the certificate of the endpoint is not ready", "error", err)
			wait = certificateRetry
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// Load makes the Secret and the ConfigMap when they are missing or wrong, and
// then serves the certificate in the Secret. Several pods can do this at the same
// time: the first one to create the Secret decides which certificate they serve.
func (c *Certificate) Load(ctx context.Context) error {
	for range 5 {
		pair, err := c.readSecret(ctx)
		if err == nil {
			err = c.publish(ctx, pair.Certificate[0])
		}
		if errors.Is(err, engine.ErrConflict) {
			continue
		}
		if err != nil {
			return err
		}
		c.current.Store(pair)
		return nil
	}
	return errors.New("the certificate of the endpoint still changes")
}

// readSecret returns the certificate in the Secret. It returns
// [engine.ErrConflict] after it changed the Secret.
func (c *Certificate) readSecret(ctx context.Context) (*tls.Certificate, error) {
	key := client.ObjectKey{Namespace: c.options.Namespace, Name: c.options.Secret}
	var secret corev1.Secret
	err := storeError(c.client.Get(ctx, key, &secret), "read the Secret %s", key.Name)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, c.createSecret(ctx)
	}
	if err != nil {
		return nil, err
	}
	pair, ok := c.usable(secret.Data)
	if !ok {
		return nil, c.remove(ctx, &secret)
	}
	return pair, nil
}

func (c *Certificate) createSecret(ctx context.Context) error {
	certificate, key, err := sign(c.options.Host, c.options.Now())
	if err != nil {
		return fmt.Errorf("make the certificate of the endpoint: %w", err)
	}
	return created(c.client.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: c.options.Namespace, Name: c.options.Secret},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: certificate, corev1.TLSPrivateKeyKey: key},
	}), "create the Secret %s", c.options.Secret)
}

// usable is false for a certificate that does not parse, has another host, or
// ends soon.
func (c *Certificate) usable(data map[string][]byte) (*tls.Certificate, bool) {
	pair, err := tls.X509KeyPair(data[corev1.TLSCertKey], data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, false
	}
	now := c.options.Now()
	ok := pair.Leaf.VerifyHostname(c.options.Host) == nil &&
		!now.Before(pair.Leaf.NotBefore) && now.Before(pair.Leaf.NotAfter.Add(-renewBefore))
	return &pair, ok
}

// publish puts the certificate in the ConfigMap. It returns [engine.ErrConflict]
// after it changed the ConfigMap.
func (c *Certificate) publish(ctx context.Context, der []byte) error {
	want := encode("CERTIFICATE", der)
	key := client.ObjectKey{Namespace: c.options.Namespace, Name: c.options.ConfigMap}
	var config corev1.ConfigMap
	err := storeError(c.client.Get(ctx, key, &config), "read the ConfigMap %s", key.Name)
	switch {
	case errors.Is(err, engine.ErrNotFound):
		return created(c.client.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
			Data:       map[string]string{caFile: string(want)},
		}), "create the ConfigMap %s", key.Name)
	case err != nil:
		return err
	case !bytes.Equal([]byte(config.Data[caFile]), want):
		return c.remove(ctx, &config)
	}
	return nil
}

// remove deletes the object unless it changed after it was read. The controller
// replaces an object instead of updating it, so it needs no right to change a
// Secret or a ConfigMap.
func (c *Certificate) remove(ctx context.Context, object client.Object) error {
	uid, version := object.GetUID(), object.GetResourceVersion()
	err := c.client.Delete(ctx, object, client.Preconditions{UID: &uid, ResourceVersion: &version})
	if err != nil && !apierrors.IsNotFound(err) {
		return storeError(err, "delete %s", object.GetName())
	}
	return engine.ErrConflict
}

// created turns a success, and an object that another pod made first, into
// [engine.ErrConflict], so that the caller reads what is stored.
func created(err error, format string, args ...any) error {
	if err == nil || apierrors.IsAlreadyExists(err) {
		return engine.ErrConflict
	}
	return storeError(err, format, args...)
}

// sign makes a certificate that is its own authority.
func sign(host string, now time.Time) (certificate, key []byte, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "windsor-controller"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certificateLifetime),
		DNSNames:              []string{host},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		return nil, nil, err
	}
	private8, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, nil, err
	}
	return encode("CERTIFICATE", der), encode("PRIVATE KEY", private8), nil
}

func encode(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}
