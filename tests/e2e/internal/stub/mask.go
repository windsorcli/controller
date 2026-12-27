package stub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"sync"
)

const masked = "message removed: it contains a secret value"

// masker replaces a text that contains a secret value. It replaces the full
// text, because the part around a value can show its length or position.
type masker struct{ forms []string }

// newMasker covers each value as plain text, in base64, with JSON escapes, and
// with URL encoding, and each line of a value that has 8 characters or more.
func newMasker(values []string) *masker {
	m := &masker{}
	for _, value := range values {
		m.add(value)
		if lines := strings.Split(value, "\n"); len(lines) > 1 {
			for _, line := range lines {
				if line = strings.TrimSpace(line); len(line) >= 8 {
					m.add(line)
				}
			}
		}
	}
	return m
}

func (m *masker) add(value string) {
	if value == "" {
		return
	}
	quoted, _ := json.Marshal(value)
	var plain bytes.Buffer
	e := json.NewEncoder(&plain)
	e.SetEscapeHTML(false)
	_ = e.Encode(value)
	m.forms = append(m.forms,
		value,
		base64.StdEncoding.EncodeToString([]byte(value)),
		base64.URLEncoding.EncodeToString([]byte(value)),
		strings.Trim(string(quoted), `"`),
		strings.Trim(strings.TrimSpace(plain.String()), `"`),
		url.QueryEscape(value),
		url.PathEscape(value),
	)
}

func (m *masker) mask(text string) string {
	for _, form := range m.forms {
		if strings.Contains(text, form) {
			return masked
		}
	}
	return text
}

// maskedWriter masks each line. It holds an incomplete line until Close.
type maskedWriter struct {
	mu   sync.Mutex
	out  io.Writer
	mask *masker
	line []byte
}

func (w *maskedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.line = append(w.line, p...)
	for {
		i := bytes.IndexByte(w.line, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := string(w.line[:i])
		w.line = w.line[i+1:]
		if _, err := io.WriteString(w.out, w.mask.mask(line)+"\n"); err != nil {
			return 0, err
		}
	}
}

func (w *maskedWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.line) == 0 {
		return nil
	}
	_, err := io.WriteString(w.out, w.mask.mask(string(w.line))+"\n")
	w.line = nil
	return err
}
