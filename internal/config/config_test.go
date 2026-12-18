package config

import (
	"os"
	"path/filepath"
	"testing"
)

type doc struct {
	Name  string  `json:"name"`
	Limit float64 `json:"limit"`
	Items []struct {
		ID string `json:"id"`
	} `json:"items"`
}

func TestDecodeInlineAndFile(t *testing.T) {
	const body = `{"//": "why", "name": "a", "limit": 0.15, "items": [{"//id": "nested comment", "id": "x"}]}`

	path := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, spec := range []string{body, "@" + path, "  @" + path + "\n"} {
		var got doc
		found, err := Decode(spec, "test", &got)
		if err != nil || !found {
			t.Fatalf("Decode = %v, %v; want found and no error", found, err)
		}
		if got.Name != "a" || got.Limit != 0.15 || len(got.Items) != 1 || got.Items[0].ID != "x" {
			t.Errorf("decoded %+v", got)
		}
	}
}

func TestDecodeEmptyIsNotAnError(t *testing.T) {
	got := doc{Name: "untouched"}
	found, err := Decode("  ", "test", &got)
	if err != nil || found || got.Name != "untouched" {
		t.Fatalf("Decode(empty) = %v, %v, %+v; want not found, no error, no change", found, err, got)
	}
}

func TestDecodeRefusesWhatItDoesNotUnderstand(t *testing.T) {
	cases := map[string]string{
		"unknown key":        `{"title": "a"}`,
		"unknown nested key": `{"items": [{"idd": "x"}]}`,
		"malformed":          `{"name": `,
		"two documents":      `{"name": "a"} {"name": "b"}`,
		"missing file":       `@/does/not/exist.json`,
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			var got doc
			if _, err := Decode(spec, "test", &got); err == nil {
				t.Fatalf("accepted silently as %+v", got)
			}
		})
	}
}
