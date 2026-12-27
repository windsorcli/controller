package stub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

// maxBlob is more than the size of any artifact that a test pushes.
const maxBlob = 64 << 20

const manifestTypes = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// pull downloads the manifest and each layer of an OCI source, and compares
// them with their digests. It signs in with the credentials that auths has for
// the host, in the format of a Docker configuration file. It supports only
// basic authentication.
func pull(ctx context.Context, sourceURL, digest string, auths map[string]dockerAuth) error {
	host, repo, ok := strings.Cut(strings.TrimPrefix(sourceURL, "oci://"), "/")
	if !ok || host == "" {
		return fail(contract.InputInvalid, "The source %s has no repository.", sourceURL)
	}
	if i := strings.LastIndex(repo, ":"); i >= 0 {
		repo = repo[:i]
	}
	base := url.URL{Scheme: "https", Host: host, Path: "/v2/" + repo}
	if plainHTTP(host) {
		base.Scheme = "http"
	}

	get := func(kind, digest string) ([]byte, error) {
		return fetch(ctx, base.String()+"/"+kind+"/"+digest, digest, auths[host])
	}
	data, err := get("manifests", digest)
	if err != nil {
		return err
	}
	var manifest struct {
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil || len(manifest.Layers) == 0 {
		return fail(contract.Internal, "The manifest %s has no layers.", digest)
	}
	for _, layer := range manifest.Layers {
		if _, err := get("blobs", layer.Digest); err != nil {
			return err
		}
	}
	return nil
}

type dockerAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// plainHTTP reports if a registry has no TLS, by the rule that Flux uses.
func plainHTTP(host string) bool {
	name, _, _ := strings.Cut(host, ":")
	return name == "localhost" || strings.HasSuffix(name, ".local") || strings.HasPrefix(name, "127.")
}

func fetch(ctx context.Context, address, digest string, auth dockerAuth) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fail(contract.Internal, "%v", err)
	}
	req.Header.Set("Accept", manifestTypes)
	if auth.Username != "" {
		req.SetBasicAuth(auth.Username, auth.Password)
	}
	res, err := http.DefaultClient.Do(req)
	if errors.Is(err, context.Canceled) {
		return nil, err
	}
	if err != nil {
		return nil, fail(contract.RegistryUnavailable, "The registry does not answer: %v", err)
	}
	defer func() { _ = res.Body.Close() }()

	switch code := res.StatusCode; {
	case code == http.StatusOK:
	case code == http.StatusUnauthorized, code == http.StatusForbidden:
		return nil, fail(contract.RegistryDenied, "The registry %s refuses the credentials with status %d.", req.URL.Host, code)
	case code == http.StatusNotFound:
		return nil, fail(contract.SourceNotFound, "The registry %s does not have %s.", req.URL.Host, digest)
	case code == http.StatusTooManyRequests, code >= 500:
		return nil, fail(contract.RegistryUnavailable, "The registry %s answers with status %d.", req.URL.Host, code)
	default:
		return nil, fail(contract.Internal, "The registry %s answers with status %d.", req.URL.Host, code)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBlob))
	if errors.Is(err, context.Canceled) {
		return nil, err
	}
	if err != nil {
		return nil, fail(contract.RegistryUnavailable, "The registry stopped the download: %v", err)
	}
	sum := sha256.Sum256(data)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest {
		return nil, fail(contract.Internal, "The registry sent %s for %s.", got, digest)
	}
	return data, nil
}

// parseAuths reads a Docker configuration file.
func parseAuths(data []byte) (map[string]dockerAuth, error) {
	var file struct {
		Auths map[string]dockerAuth `json:"auths"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, errors.New("not a Docker configuration file")
	}
	return file.Auths, nil
}
