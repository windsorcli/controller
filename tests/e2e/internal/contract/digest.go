package contract

import (
	"bytes"
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Canonical returns the canonical JSON of a value, as RFC 8785 defines it. Two
// programs that hash the same value then get the same digest.
func Canonical(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := writeCanonical(&out, generic); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func writeCanonical(out *bytes.Buffer, v any) error {
	switch v := v.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case string:
		writeString(out, v)
	case float64:
		out.WriteString(formatNumber(v))
	case []any:
		out.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonical(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, compareUTF16)
		out.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			writeString(out, key)
			out.WriteByte(':')
			if err := writeCanonical(out, v[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return fmt.Errorf("no canonical JSON for %T", v)
	}
	return nil
}

// compareUTF16 compares UTF-16 code units, which order the characters above
// U+FFFF differently from the bytes of UTF-8.
func compareUTF16(a, b string) int {
	return slices.CompareFunc(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)), cmp.Compare[uint16])
}

func writeString(out *bytes.Buffer, s string) {
	out.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\t':
			out.WriteString(`\t`)
		case '\n':
			out.WriteString(`\n`)
		case '\f':
			out.WriteString(`\f`)
		case '\r':
			out.WriteString(`\r`)
		default:
			if r < 0x20 {
				_, _ = fmt.Fprintf(out, `\u%04x`, r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}

// formatNumber formats a number as ECMAScript does.
func formatNumber(f float64) string {
	if f == 0 {
		return "0"
	}
	if abs := math.Abs(f); abs >= 1e-6 && abs < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, exponent, _ := strings.Cut(s, "e")
	return mantissa + "e" + exponent[:1] + strings.TrimLeft(exponent[1:], "0")
}

// Digest returns the SHA-256 of the canonical JSON of a value.
func Digest(v any) (string, error) {
	data, err := Canonical(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// InputDigest returns the digest of the contents of input.json and
// secrets.json. secrets is nil when the directory has no secrets.json. The
// digest covers the fields that this package does not know.
func InputDigest(input, secrets []byte) (string, error) {
	var in any
	if err := decodeOne(input, &in); err != nil {
		return "", fmt.Errorf("input.json: %w", err)
	}
	list := []any{}
	if secrets != nil {
		var file struct {
			Salt    string `json:"salt"`
			Secrets []any  `json:"secrets"`
		}
		if err := decodeOne(secrets, &file); err != nil {
			return "", fmt.Errorf("secrets.json: %w", err)
		}
		salt, err := base64.StdEncoding.DecodeString(file.Salt)
		if err != nil {
			return "", errors.New("secrets.json: the salt is not base64")
		}
		for i, item := range file.Secrets {
			secret, ok := item.(map[string]any)
			if !ok {
				return "", fmt.Errorf("secrets.json: entry %d is not an object", i)
			}
			data, _ := secret["data"].(map[string]any)
			for key, value := range data {
				text, ok := value.(string)
				if !ok {
					return "", fmt.Errorf("secrets.json: entry %d has a value that is not a string", i)
				}
				mac := hmac.New(sha256.New, salt)
				mac.Write([]byte(text))
				data[key] = "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
			}
			list = append(list, secret)
		}
	}
	return Digest(map[string]any{"input": in, "secrets": list})
}

func decodeOne(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(v); err != nil {
		return errors.New("the file is not valid JSON")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the file has more than one JSON value")
	}
	return nil
}

// PlanDigest returns the digest that a document of a good plan has. An apply
// that makes the same changes to the same input has the same digest, because
// the digest leaves out what only the apply knows.
func PlanDigest(doc Document) (string, error) {
	changes := slices.Clone(doc.Changes)
	for i := range changes {
		changes[i].Applied = nil
	}
	kustomizations := slices.Clone(doc.Kustomizations)
	for i := range kustomizations {
		kustomizations[i].Health = nil
	}
	return Digest(map[string]any{
		"schemaVersion":  doc.SchemaVersion,
		"inputDigest":    doc.InputDigest,
		"changes":        emptyList(changes),
		"kustomizations": emptyList(kustomizations),
	})
}

// InventoryDigest returns the digest of the identifiers in a Flux inventory.
func InventoryDigest(ids []string) (string, error) {
	sorted := emptyList(slices.Clone(ids))
	slices.Sort(sorted)
	return Digest(sorted)
}

func emptyList[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
