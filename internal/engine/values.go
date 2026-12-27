package engine

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
)

const hidden = "[hidden]"

// Values are bytes with secret values in them. Every way to print them gives a
// fixed text, and they have no JSON form. Convert them to []byte only to send or
// parse them.
type Values []byte

// String returns a fixed text.
func (Values) String() string { return hidden }

// GoString returns a fixed text.
func (Values) GoString() string { return hidden }

// Format writes a fixed text for every verb.
func (Values) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, hidden) }

// LogValue returns a fixed text.
func (Values) LogValue() slog.Value { return slog.StringValue(hidden) }

// MarshalJSON always fails, so that a stored object cannot contain the values.
func (Values) MarshalJSON() ([]byte, error) {
	return nil, errors.New("secret values have no JSON form")
}
