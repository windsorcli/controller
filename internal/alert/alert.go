// Package alert sends alerts to Slack and to a webhook. An alert has the names
// of a context and a run, and no text from Flux or windsor, because either can
// have a secret value in it.
package alert

import (
	"encoding/json"
	"fmt"
	"time"
)

// Kind is what an alert reports.
type Kind string

const (
	// RunFailed is a run that ended Failed.
	RunFailed Kind = "RunFailed"
	// RunHeld is a run that waits for an approval.
	RunHeld Kind = "RunHeld"
	// ContextUnhealthy is a context whose objects stopped being ready after a
	// run applied.
	ContextUnhealthy Kind = "ContextUnhealthy"
)

// Alert is one thing that happened.
type Alert struct {
	Kind    Kind      `json:"kind"`
	Context string    `json:"context"`
	Run     string    `json:"run"`
	Reason  string    `json:"reason,omitempty"`
	Time    time.Time `json:"time"`
}

// summary is the sentence that a person reads. Each kind MUST have its case.
func (a Alert) summary() string {
	switch a.Kind {
	case RunFailed:
		return fmt.Sprintf("Run %s of the context %s failed, reason %s.", a.Run, a.Context, a.Reason)
	case RunHeld:
		return fmt.Sprintf("Run %s of the context %s is held and waits for an approval.", a.Run, a.Context)
	case ContextUnhealthy:
		return fmt.Sprintf("The context %s is unhealthy after run %s applied.", a.Context, a.Run)
	}
	return fmt.Sprintf("%s: run %s of the context %s.", a.Kind, a.Run, a.Context)
}

func slackBody(a Alert) ([]byte, error) {
	return json.Marshal(map[string]string{"text": a.summary()})
}
