// Package config decodes the gateway's JSON configuration documents.
//
// Every document follows the same three rules, kept in one place so that the
// upstream, pricing and account files cannot drift apart in how they treat a
// typo.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Decode reads a configuration document into v. what names the document in
// error messages.
//
// The spec is either inline JSON or "@" followed by a path to a file holding
// the same JSON. The file form exists because the useful configurations are
// several lines long, and a several-line value inside a compose file's
// environment block is a value nobody will edit correctly.
//
// An empty spec leaves v untouched and reports false: every document here is
// optional.
func Decode(spec, what string, v any) (bool, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return false, nil
	}

	raw := []byte(spec)
	if path, ok := strings.CutPrefix(spec, "@"); ok {
		b, err := os.ReadFile(strings.TrimSpace(path))
		if err != nil {
			return false, fmt.Errorf("read %s file: %w", what, err)
		}
		raw = b
	}

	raw, err := stripComments(raw)
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", what, err)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	// A typo in a key would otherwise be silently ignored, and the first
	// symptom would be the gateway behaving as if a setting had never been
	// written -- which it had not.
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return false, fmt.Errorf("parse %s: %w", what, err)
	}
	return true, nil
}

// stripComments drops object keys beginning with "//", at any depth.
//
// JSON has no comments, and these files are the ones a reader edits: the fields
// that matter are the ones whose consequences are not obvious from their names,
// and a config template that cannot explain itself sends people to the source.
// The "//" convention is old and unambiguous, and stripping the keys here means
// the strict decode still catches a real typo rather than treating every
// unknown key as prose.
func stripComments(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	// Keep numbers as written. A round trip through float64 would be harmless
	// for prices and is still not this function's decision to make.
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	// Two documents pasted into one file would otherwise load the first and
	// ignore the second.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after the JSON document")
	}
	return json.Marshal(strip(doc))
}

func strip(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if strings.HasPrefix(k, "//") {
				delete(t, k)
				continue
			}
			t[k] = strip(child)
		}
	case []any:
		for i, child := range t {
			t[i] = strip(child)
		}
	}
	return v
}
