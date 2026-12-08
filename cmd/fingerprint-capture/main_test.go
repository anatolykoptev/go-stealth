package main

// Mutation: replacing extractDumpDOMBody's body with `return b` (the pre-fix
// behaviour) makes the HTML-wrapped cases fail by assertion.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/anatolykoptev/go-stealth/internal/fingerprint"
)

func TestExtractDumpDOMBody(t *testing.T) {
	t.Parallel()

	chromeDump := string(readChromeDumpFixture(t))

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
			name:  "raw json containing pre inside a string stays unchanged",
			input: `{"note":"<preview>"}`,
			want:  `{"note":"<preview>"}`,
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

func readChromeDumpFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "chrome_dump_dom.html"))
	if err != nil {
		t.Fatalf("read chrome dump fixture: %v", err)
	}
	return b
}

func writeChromeStandin(t *testing.T, output []byte) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script chrome stand-in requires a POSIX shell")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "output"), output, 0o644); err != nil {
		t.Fatalf("write stand-in output: %v", err)
	}
	bin := filepath.Join(dir, "chrome")
	script := "#!/bin/sh\ncat \"$(dirname \"$0\")/output\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write chrome stand-in: %v", err)
	}
	return bin
}

// Mutation: returning the raw chrome output (return out, nil) from captureWithChrome makes this fail by assertion.
func TestCaptureWithChrome_UnwrapsDumpDOMOutput(t *testing.T) {
	t.Parallel()

	t.Run("chrome dump dom output", func(t *testing.T) {
		t.Parallel()
		bin := writeChromeStandin(t, readChromeDumpFixture(t))
		got, err := captureWithChrome(bin, "https://echo.invalid/", "headless", "")
		if err != nil {
			t.Fatalf("captureWithChrome: %v", err)
		}
		raw, err := fingerprint.ParseRaw(got)
		if err != nil {
			t.Fatalf("ParseRaw captured body: %v (body %q)", err, got)
		}
		if a, _ := raw["a"].(string); a != "x & y" {
			t.Fatalf("a = %q, want %q", a, "x & y")
		}
		if b, _ := raw["b"].(string); b != "<tag>" {
			t.Fatalf("b = %q, want %q", b, "<tag>")
		}
	})

	t.Run("raw json containing pre inside a string", func(t *testing.T) {
		t.Parallel()
		want := []byte(`{"note":"<preview>"}`)
		bin := writeChromeStandin(t, want)
		got, err := captureWithChrome(bin, "https://echo.invalid/", "headless", "")
		if err != nil {
			t.Fatalf("captureWithChrome: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("raw JSON changed:\n got: %q\nwant: %q", got, want)
		}
		raw, err := fingerprint.ParseRaw(got)
		if err != nil {
			t.Fatalf("ParseRaw captured body: %v", err)
		}
		if note, _ := raw["note"].(string); note != "<preview>" {
			t.Fatalf("note = %q, want %q", note, "<preview>")
		}
	})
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
