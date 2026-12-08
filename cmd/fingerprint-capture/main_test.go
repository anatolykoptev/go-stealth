package main

// Mutation: replacing extractDumpDOMBody's body with `return b` (the pre-fix
// behaviour) makes cases 1, 2 and 4 fail by assertion.

import (
	"encoding/json"
	"testing"

	"github.com/anatolykoptev/go-stealth/internal/fingerprint"
)

func TestExtractDumpDOMBody(t *testing.T) {
	t.Parallel()

	chromeDump := `<html><head><meta name="color-scheme" content="light dark"></head><body><pre style="word-wrap: break-word; white-space: pre-wrap;">{"a":"x &amp; y","b":"&lt;tag&gt;"}</pre></body></html>` + "\n"

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "realistic chrome dump with attributes and entities",
			input: chromeDump,
			want:  `{"a":"x & y","b":"<tag>"}`,
		},
		{
			name:  "bare pre without attributes",
			input: `<pre>{"a":1}</pre>`,
			want:  `{"a":1}`,
		},
		{
			name:  "already raw json returned unchanged",
			input: `{"a":1}`,
			want:  `{"a":1}`,
		},
		{
			name:  "closing pre inside a json string value uses the last closing tag",
			input: `<pre style="x">{"a":"</pre> still json"}</pre></body></html>`,
			want:  `{"a":"</pre> still json"}`,
		},
		{
			name:  "leading and trailing whitespace trimmed",
			input: "  \n" + chromeDump + "\n\t ",
			want:  `{"a":"x & y","b":"<tag>"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := extractDumpDOMBody([]byte(tc.input))
			if string(got) != tc.want {
				t.Fatalf("extractDumpDOMBody mismatch:\n got: %q\nwant: %q", got, tc.want)
			}
			if !json.Valid(got) {
				t.Fatalf("extracted body is not valid JSON: %q", got)
			}
		})
	}
}

// TestExtractDumpDOMBody_ParseRaw feeds the realistic Chrome dump through the
// same fingerprint.ParseRaw the capture tool uses. ParseRaw is a pure
// json.Unmarshal wrapper, so it needs neither network nor a fixture file.
func TestExtractDumpDOMBody_ParseRaw(t *testing.T) {
	t.Parallel()

	input := `<html><head><meta name="color-scheme" content="light dark"></head><body><pre style="word-wrap: break-word; white-space: pre-wrap;">{"tls":{"ja3":"abc"},"user_agent":"UA &amp; Co"}</pre></body></html>` + "\n"
	raw, err := fingerprint.ParseRaw(extractDumpDOMBody([]byte(input)))
	if err != nil {
		t.Fatalf("ParseRaw: %v", err)
	}
	ua, _ := raw["user_agent"].(string)
	if ua != "UA & Co" {
		t.Fatalf("user_agent = %q, want %q", ua, "UA & Co")
	}
}
