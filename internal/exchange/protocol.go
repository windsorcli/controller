// Package exchange carries [engine.Exchange] over HTTPS. The controller runs the
// [Server], and the runner in a run's container uses the [Client]. The package
// MUST NOT import a Kubernetes package, which lint enforces.
//
// Each request is a POST with a bearer token, and {step} is plan or apply:
//
//   - /runs/{run}/{step}/input has no body. The answer is a JSON object with the
//     fields document, secrets, and plan, each in base64.
//   - /runs/{run}/{step}/outcome has the outcome document of windsor as its body,
//     and the exit code of windsor in the header Windsor-Exit-Code. A request
//     without the header counts as exit code 1, so only a request that states the
//     exit code 0 can report a success.
//
// A 2xx status means that the controller accepted the request. Each 4xx status
// except 408 and 429 is a refusal, and the same request can never succeed. After
// any other answer, and after no answer, the runner can send the request again.
package exchange

import (
	"net/http"
	"net/url"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

const (
	exitCodeHeader = "Windsor-Exit-Code"

	// maxDocument is the largest outcome document in bytes. It is far above the
	// largest plan that a store can hold, so that the engine is the one that
	// refuses a plan for its size.
	maxDocument = 16 << 20

	// The controller reads a request within readTimeout, and the engine answers
	// it within engineTimeout. The client waits longer than both together,
	// because the input is lost when the engine gives it to a client that left.
	readTimeout   = 30 * time.Second
	engineTimeout = 30 * time.Second
	writeTimeout  = 75 * time.Second
	clientTimeout = 90 * time.Second

	connectTimeout = 5 * time.Second
)

// inputAnswer is the body of an answer to an input request. The fields are bytes,
// because the runner writes exactly what the engine gave.
type inputAnswer struct {
	Document []byte `json:"document"`
	Secrets  []byte `json:"secrets,omitempty"`
	Plan     []byte `json:"plan,omitempty"`
}

// requestPath returns the path of a request. The action is input or outcome.
func requestPath(run string, kind engine.CommandKind, action string) string {
	return "/runs/" + url.PathEscape(run) + "/" + url.PathEscape(string(kind)) + "/" + action
}

// refusal reports whether a request with the status can never succeed.
func refusal(status int) bool {
	return status >= 400 && status < 500 &&
		status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}
