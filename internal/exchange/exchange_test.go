package exchange_test

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/exchange"
	"github.com/windsorcli/controller/internal/runner/runnertest"
)

const (
	token  = "right-token"
	secret = "correct-horse-battery-staple"
)

var command = engine.CommandRef{Run: "prod-1", Kind: engine.CommandPlan, UID: "uid-1"}

// fake is an exchange and an authenticator that answers what a test sets.
type fake struct {
	input   engine.Input
	err     error
	authErr error
	reports []engine.Report
	asked   []engine.CommandRef
}

func (f *fake) Authenticate(_ context.Context, got string) (engine.CommandRef, error) {
	switch {
	case f.authErr != nil:
		return engine.CommandRef{}, f.authErr
	case got != token:
		return engine.CommandRef{}, engine.ErrRefused
	}
	return command, nil
}

func (f *fake) Input(_ context.Context, c engine.CommandRef) (engine.Input, error) {
	f.asked = append(f.asked, c)
	return f.input, f.err
}

func (f *fake) Outcome(_ context.Context, c engine.CommandRef, report engine.Report) error {
	f.asked = append(f.asked, c)
	f.reports = append(f.reports, report)
	return f.err
}

func TestServer(t *testing.T) {
	const input, outcome = "/runs/prod-1/plan/input", "/runs/prod-1/plan/outcome"
	refused := fmt.Errorf("the run has another outcome: %w", engine.ErrRefused)
	for name, test := range map[string]struct {
		method  string
		path    string
		auth    string
		code    string
		body    io.Reader
		err     error
		authErr error
		want    int
		// report is what the exchange gets. A nil report means that no call
		// reaches the exchange, unless called is true.
		report *engine.Report
		called bool
	}{
		"right sender":                 {path: outcome, auth: "Bearer " + token, code: "0", want: 204, report: &engine.Report{Document: []byte("{}")}},
		"failed windsor":               {path: outcome, auth: "bearer " + token, code: "137", want: 204, report: &engine.Report{ExitCode: 137, Document: []byte("{}")}},
		"no exit code":                 {path: outcome, auth: "Bearer " + token, want: 204, report: &engine.Report{ExitCode: 1, Document: []byte("{}")}},
		"bad exit code":                {path: outcome, auth: "Bearer " + token, code: "zero", want: 400},
		"no token":                     {path: outcome, want: 401},
		"empty token":                  {path: outcome, auth: "Bearer ", want: 401},
		"basic auth":                   {path: outcome, auth: "Basic " + token, want: 401},
		"unknown token":                {path: outcome, auth: "Bearer wrong", want: 401},
		"unknown token for the input":  {path: input, auth: "Bearer wrong", want: 401},
		"another run":                  {path: "/runs/prod-2/plan/outcome", auth: "Bearer " + token, want: 403},
		"another step":                 {path: "/runs/prod-1/apply/outcome", auth: "Bearer " + token, want: 403},
		"input of another run":         {path: "/runs/prod-2/plan/input", auth: "Bearer " + token, want: 403},
		"token cannot be checked":      {path: outcome, auth: "Bearer " + token, authErr: errors.New(secret), want: 503},
		"body too large":               {path: outcome, auth: "Bearer " + token, body: bytes.NewReader(make([]byte, 16<<20+1)), want: 413},
		"body cut off":                 {path: outcome, auth: "Bearer " + token, body: iotest.ErrReader(io.ErrUnexpectedEOF), want: 408},
		"refused outcome":              {path: outcome, auth: "Bearer " + token, err: refused, want: 409, called: true},
		"refused input":                {path: input, auth: "Bearer " + token, err: refused, want: 409, called: true},
		"engine error for the outcome": {path: outcome, auth: "Bearer " + token, err: errors.New(secret), want: 503, called: true},
		"engine error for the input":   {path: input, auth: "Bearer " + token, err: errors.New(secret), want: 503, called: true},
		"input":                        {path: input, auth: "Bearer " + token, want: 200, called: true},
		"GET":                          {method: http.MethodGet, path: input, auth: "Bearer " + token, want: 405},
		"unknown path":                 {path: "/runs/prod-1/plan/log", auth: "Bearer " + token, want: 404},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{input: engine.Input{Document: []byte("{}")}, err: test.err, authErr: test.authErr}
			var log bytes.Buffer
			server := exchange.NewServer(exchange.ServerOptions{
				Exchange: f, Authenticator: f, Log: slog.New(slog.NewTextHandler(&log, nil)),
			})
			if test.method == "" {
				test.method = http.MethodPost
			}
			if test.body == nil {
				test.body = strings.NewReader("{}")
			}
			request := httptest.NewRequest(test.method, test.path, test.body)
			if test.auth != "" {
				request.Header.Set("Authorization", test.auth)
			}
			if test.code != "" {
				request.Header.Set("Windsor-Exit-Code", test.code)
			}
			answer := httptest.NewRecorder()
			server.Handler().ServeHTTP(answer, request)

			if answer.Code != test.want {
				t.Errorf("the status is %d, want %d: %s", answer.Code, test.want, answer.Body)
			}
			if strings.Contains(answer.Body.String(), secret) {
				t.Errorf("the answer has the text of an internal error: %s", answer.Body)
			}
			if strings.Contains(log.String(), token) {
				t.Errorf("the log has the token: %s", &log)
			}
			if called := len(f.asked) > 0; called != (test.called || test.report != nil) {
				t.Errorf("the exchange was called: %t", called)
			}
			for _, ref := range f.asked {
				if ref != command {
					t.Errorf("the exchange got the command %v, want %v", ref, command)
				}
			}
			if test.report != nil && (len(f.reports) != 1 || !reflect.DeepEqual(f.reports[0], *test.report)) {
				t.Errorf("the exchange got the reports %v, want %v", f.reports, *test.report)
			}
		})
	}
}

// newClient returns a client for a server with the URL, and its token file.
func newClient(t *testing.T, url, ca string) (*exchange.Client, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := exchange.NewClient(exchange.ClientOptions{
		URL: url, Run: command.Run, Kind: command.Kind, TokenFile: file, CAFile: ca,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, file
}

func TestClient(t *testing.T) {
	// The values are not text in UTF-8, because the client MUST NOT change a byte.
	want := engine.Input{Document: []byte("{ }\n\xff"), Secrets: engine.Values("\x00\xfe"), Plan: []byte("[1.0]\n\n")}
	f := &fake{input: want}
	endpoint := runnertest.NewEndpoint(t, f)
	endpoint.Token(token, command)
	client, file := newClient(t, endpoint.URL, endpoint.CAFile)

	got, err := client.Input(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Document, want.Document) || !bytes.Equal(got.Secrets, want.Secrets) || !bytes.Equal(got.Plan, want.Plan) {
		t.Error("the input changed on its way")
	}
	report := engine.Report{ExitCode: 3, Document: want.Document}
	if err := client.Outcome(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	if len(f.reports) != 1 || !reflect.DeepEqual(f.reports[0], report) {
		t.Errorf("the exchange got %v, want %v", f.reports, report)
	}

	if err := client.Outcome(t.Context(), engine.Report{Document: make([]byte, 16<<20+1)}); !errors.Is(err, engine.ErrRefused) {
		t.Errorf("the error for a large document is %v, want ErrRefused", err)
	}
	if err := os.WriteFile(file, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.Outcome(t.Context(), report); !errors.Is(err, engine.ErrRefused) {
		t.Errorf("the error for a wrong token is %v, want ErrRefused", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := client.Outcome(t.Context(), report); err == nil || errors.Is(err, engine.ErrRefused) {
		t.Errorf("the error for a missing token is %v, want one that is not ErrRefused", err)
	}
}

// TestClientStatus wants a refusal only for a status that stays the same.
func TestClientStatus(t *testing.T) {
	for status, refused := range map[int]bool{
		307: false, 400: true, 401: true, 403: true, 404: true, 408: false,
		409: true, 413: true, 429: false, 500: false, 502: false, 503: false,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			requests := 0
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.Header().Set("Location", "/other")
				w.WriteHeader(status)
			}))
			client, _ := newClient(t, startTLS(t, server), caFile(t, server))
			err := client.Outcome(t.Context(), engine.Report{Document: []byte("{}")})
			if err == nil || errors.Is(err, engine.ErrRefused) != refused {
				t.Errorf("the error is %v, want ErrRefused: %t", err, refused)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Errorf("the error has the token: %v", err)
			}
			if requests != 1 {
				t.Errorf("the client sent %d requests, want 1", requests)
			}
		})
	}
}

// TestClientInputError wants no part of an answer in an error.
func TestClientInputError(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"secrets": "`+secret+`"`)
	}))
	client, _ := newClient(t, startTLS(t, server), caFile(t, server))
	_, err := client.Input(t.Context())
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("the error is %v", err)
	}
}

// TestClientOtherCertificate wants no request to a server that the CA did not
// sign, because the request has the token in it.
func TestClientOtherCertificate(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the server got a request")
	}))
	endpoint := runnertest.NewEndpoint(t, &fake{})
	client, _ := newClient(t, startTLS(t, server), endpoint.CAFile)
	if err := client.Outcome(t.Context(), engine.Report{}); err == nil || errors.Is(err, engine.ErrRefused) {
		t.Errorf("the error is %v, want one that is not ErrRefused", err)
	}
}

// TestShutdown stops the server while the engine works on an input. The client
// MUST still get it, because the engine gives it once.
func TestShutdown(t *testing.T) {
	slow := &slowExchange{asked: make(chan struct{}), answer: make(chan struct{})}
	endpoint := runnertest.NewEndpoint(t, slow)
	endpoint.Token(token, command)
	client, _ := newClient(t, endpoint.URL, endpoint.CAFile)
	got := make(chan error, 1)
	go func() {
		_, err := client.Input(t.Context())
		got <- err
	}()
	<-slow.asked
	stopped := make(chan struct{})
	go func() {
		endpoint.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Error("the server ended before it answered")
	case <-time.After(100 * time.Millisecond):
	}
	close(slow.answer)
	if err := <-got; err != nil {
		t.Errorf("the client got no input: %v", err)
	}
	<-stopped
}

type slowExchange struct {
	fake
	asked, answer chan struct{}
}

func (s *slowExchange) Input(context.Context, engine.CommandRef) (engine.Input, error) {
	close(s.asked)
	<-s.answer
	return engine.Input{Document: []byte("{}")}, nil
}

func startTLS(t *testing.T, server *httptest.Server) string {
	t.Helper()
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.URL
}

func caFile(t *testing.T, server *httptest.Server) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "ca.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestNewClient(t *testing.T) {
	for name, o := range map[string]exchange.ClientOptions{
		"no TLS":  {URL: "http://controller", Run: "prod-1", Kind: engine.CommandPlan},
		"no host": {URL: "https://", Run: "prod-1", Kind: engine.CommandPlan},
		"user":    {URL: "https://me@controller", Run: "prod-1", Kind: engine.CommandPlan},
		"query":   {URL: "https://controller?a=b", Run: "prod-1", Kind: engine.CommandPlan},
		"no run":  {URL: "https://controller", Kind: engine.CommandPlan},
		"step":    {URL: "https://controller", Run: "prod-1", Kind: "destroy"},
	} {
		if _, err := exchange.NewClient(o); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
