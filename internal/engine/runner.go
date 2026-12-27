package engine

import (
	"context"
	"encoding/json"
	"errors"
)

// CommandKind is what a command does.
type CommandKind string

const (
	// CommandPlan is the command windsor plan. It changes nothing.
	CommandPlan CommandKind = "plan"
	// CommandApply is the command windsor apply.
	CommandApply CommandKind = "apply"
)

// Command is what a [Runner] needs to start one command. It has no input,
// because a started command asks for it through an [Exchange].
type Command struct {
	Name string
	Run  string
	Kind CommandKind
}

// State is how far a command is.
type State string

const (
	// StateRunning is a command that runs, that will start, or that is about to
	// stop.
	StateRunning State = "Running"
	// StateExited is a command that ended by itself or at a limit.
	StateExited State = "Exited"
	// StateLost is a command that something outside it removed or stopped, or that
	// ended because it got no input.
	StateLost State = "Lost"
)

// Status is what a runner knows about a command.
type Status struct {
	// UID identifies this start of the command.
	UID   string
	State State
	// Message describes why the command is Exited or Lost, such as its exit code
	// or the limit that it reached. It MUST NOT have output of the command in it,
	// because that output can have secret values.
	Message string
}

// Runner starts, watches, and stops commands.
//
// A Runner MUST meet these rules:
//
//   - A name starts at most once, also when two instances start it at the same
//     time, and also after the command ended or was stopped.
//   - A command that is Exited or Lost, or that Status does not find, has no
//     process left, and it already sent every report that it sends.
//   - A stopped command ends within a limit, with every process that it started.
//   - An error or a message has no secret value in it.
type Runner interface {
	// Start starts the command, or finds the one that has the name, and returns
	// its UID.
	Start(ctx context.Context, c Command) (uid string, err error)
	// Status returns the state of a command, or ErrNotFound.
	Status(ctx context.Context, name string) (Status, error)
	// Wait returns when the state is no longer StateRunning. It returns
	// ErrNotFound for a command that does not exist, and the error of ctx when ctx
	// ends first.
	Wait(ctx context.Context, name string) (Status, error)
	// Stop asks a command to end and does not wait for it. It returns nil for a
	// command that ended or does not exist.
	Stop(ctx context.Context, name string) error
}

// ErrRefused means that an [Exchange] did not accept a request, and that the
// same request can never succeed. After any other error, the command side MAY
// send the request again.
var ErrRefused = errors.New("refused")

// CommandRef identifies the command that sends a request. The adapter MUST get
// it from what it knows about the command, and MUST NOT take it from the
// request.
type CommandRef struct {
	Run  string
	Kind CommandKind
	UID  string
}

// Input is what a command reads.
type Input struct {
	// Document is the content of input.json.
	Document []byte
	// Secrets is the content of secrets.json, or empty when the input has no
	// secrets.
	Secrets Values
	// Plan is the document of the plan to apply. It is empty for a plan command.
	Plan []byte
}

// WrittenSecrets returns the names of the Secrets that windsor can have in the
// cluster after an apply with this input. An apply that did not succeed can have
// left those of the last apply that did. An error has no secret value in it.
func (i Input) WrittenSecrets(applied bool) ([]ObjectName, error) {
	var names []ObjectName
	if len(i.Secrets) > 0 {
		var err error
		if names, err = secretNames(i.Secrets); err != nil {
			return nil, err
		}
	}
	if applied {
		return names, nil
	}
	var doc struct {
		PreviousSecrets []ObjectName `json:"previousSecrets"`
	}
	if err := json.Unmarshal(i.Document, &doc); err != nil {
		return nil, errors.New("the input.json is not valid")
	}
	return sortedNames(append(names, doc.PreviousSecrets...)), nil
}

// Report is how a command ended.
type Report struct {
	ExitCode int
	// Document is the outcome document. A command that wrote none sends no report.
	Document []byte
}

// Exchange is the side of the engine that a command talks to. An [Engine] is one.
type Exchange interface {
	// Input gives the input of a command. It succeeds once: the engine stores that
	// it gave the input before it returns it, and refuses each later request.
	Input(ctx context.Context, c CommandRef) (Input, error)
	// Outcome stores the outcome of a command. It accepts the same document again,
	// and refuses another one.
	Outcome(ctx context.Context, c CommandRef, r Report) error
}
