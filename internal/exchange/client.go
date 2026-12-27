package exchange

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/windsorcli/controller/internal/engine"
)

// ClientOptions are what a [Client] needs.
type ClientOptions struct {
	// URL is the address of the controller. It MUST start with https.
	URL string
	Run string
	// Kind is the {step} of the path.
	Kind engine.CommandKind
	// TokenFile has the token of the command, and CAFile has the certificates that
	// can sign the certificate of the controller. The client reads both files for
	// each request, because they change while a command runs.
	TokenFile string
	CAFile    string
}

// Client sends the requests of one command. Each method sends one request, and
// the caller decides whether to send it again. An error wraps
// [engine.ErrRefused] when the same request can never succeed. No error has the
// token or a part of the input in it.
type Client struct {
	options ClientOptions
	base    string
}

// NewClient returns a client, or an error for options that can never work.
func NewClient(o ClientOptions) (*Client, error) {
	base, err := url.Parse(o.URL)
	switch {
	case err != nil:
		return nil, errors.New("the URL of the controller is not valid")
	case base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "":
		return nil, errors.New("the URL of the controller must be https://<host>, with no user and no query")
	case o.Run == "":
		return nil, errors.New("the name of the run is empty")
	case o.Kind != engine.CommandPlan && o.Kind != engine.CommandApply:
		return nil, fmt.Errorf("the step is %q, and it must be plan or apply", o.Kind)
	}
	return &Client{options: o, base: strings.TrimSuffix(base.String(), "/")}, nil
}

// Kind returns what the command does.
func (c *Client) Kind() engine.CommandKind { return c.options.Kind }

// Input asks for the input of the command. The controller gives it once. When the
// answer gets lost, the next request is refused.
func (c *Client) Input(ctx context.Context) (engine.Input, error) {
	data, err := c.send(ctx, "input", nil, nil)
	if err != nil {
		return engine.Input{}, err
	}
	var answer inputAnswer
	if err := json.Unmarshal(data, &answer); err != nil || len(answer.Document) == 0 {
		return engine.Input{}, errors.New("the answer of the controller is not an input")
	}
	return engine.Input{Document: answer.Document, Secrets: answer.Secrets, Plan: answer.Plan}, nil
}

// Outcome sends how the command ended. The controller accepts the same report
// again.
func (c *Client) Outcome(ctx context.Context, report engine.Report) error {
	if len(report.Document) > maxDocument {
		return fmt.Errorf("%s: %w", tooLargeMessage(), engine.ErrRefused)
	}
	header := http.Header{
		"Content-Type": {"application/json"},
		exitCodeHeader: {strconv.Itoa(report.ExitCode)},
	}
	_, err := c.send(ctx, "outcome", header, report.Document)
	return err
}

func (c *Client) send(ctx context.Context, action string, header http.Header, body []byte) ([]byte, error) {
	target := c.base + requestPath(c.options.Run, c.options.Kind, action)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if header != nil {
		request.Header = header
	}
	token, err := os.ReadFile(c.options.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("read the token: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		err := fmt.Errorf("the controller answers %d: %s", response.StatusCode, strings.TrimSpace(string(message)))
		if refusal(response.StatusCode) {
			err = fmt.Errorf("%w (%w)", err, engine.ErrRefused)
		}
		return nil, err
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("read the answer of the controller: %w", err)
	}
	return data, nil
}

// client returns an HTTP client for one request. It follows no redirect and uses
// no proxy, so that the token and the input stay between the runner and the
// controller. It keeps no connection open, because the controller can restart
// between two requests. The time to connect is short, because the address of a
// controller that is gone can stay silent.
func (c *Client) client() (*http.Client, error) {
	data, err := os.ReadFile(c.options.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read the CA certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("the file %s has no CA certificate", c.options.CAFile)
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: connectTimeout}).DialContext,
			TLSHandshakeTimeout: connectTimeout,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots},
			DisableKeepAlives:   true,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       clientTimeout,
	}, nil
}
