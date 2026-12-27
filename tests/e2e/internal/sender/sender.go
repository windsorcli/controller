// Package sender sends an outcome document as a runner does.
package sender

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Run sends the document once for each --token. It returns a JSON object with
// the HTTP status of each request, by the name of its token. A token with no
// value sends a request with no Authorization header.
//
// The environment variables URL and METHOD have the endpoint, and CA_FILE has the
// path of the certificate authority that signed its certificate. {run} and
// {step} in the URL become the values of the flags.
func Run(args []string, getenv func(string) string, stderr io.Writer) ([]byte, error) {
	flags := flag.NewFlagSet("sender", flag.ContinueOnError)
	flags.SetOutput(stderr)
	run := flags.String("run", "", "the name of the Run")
	step := flags.String("step", "", "plan or apply")
	document := flags.String("document", "", "the outcome document")
	var names []string
	tokens := map[string]string{}
	flags.Func("token", "<name>=<token>", func(arg string) error {
		name, token, ok := strings.Cut(arg, "=")
		if !ok {
			return fmt.Errorf("%q has no name", arg)
		}
		names = append(names, name)
		tokens[name] = token
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return nil, err
	}

	url := strings.NewReplacer("{run}", *run, "{step}", *step).Replace(getenv("URL"))
	authority, err := os.ReadFile(getenv("CA_FILE"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(authority) {
		return nil, fmt.Errorf("the file %s has no certificate", getenv("CA_FILE"))
	}
	httpClient := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}},
	}
	statuses := map[string]int{}
	for _, name := range names {
		request, err := http.NewRequest(getenv("METHOD"), url, strings.NewReader(*document))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		if tokens[name] != "" {
			request.Header.Set("Authorization", "Bearer "+tokens[name])
		}
		response, err := httpClient.Do(request)
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		_ = response.Body.Close()
		_, _ = fmt.Fprintf(stderr, "%s: %s %s\n", name, response.Status, body)
		statuses[name] = response.StatusCode
	}
	return json.Marshal(statuses)
}
