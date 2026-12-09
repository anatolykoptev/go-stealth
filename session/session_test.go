package session

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	stealth "github.com/anatolykoptev/go-stealth"
)

func TestNew_DefaultProfile(t *testing.T) {
	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}
	if s.ID == "" {
		t.Fatal("expected non-empty ID")
	}
	if s.Profile().UserAgent == "" {
		t.Fatal("expected non-empty profile UA")
	}
	if s.Profile().Browser == "" {
		t.Fatal("expected non-empty browser metadata")
	}
	if s.CreatedAt.IsZero() {
		t.Fatal("expected non-zero CreatedAt")
	}
}

func TestNew_WithProfile(t *testing.T) {
	p := stealth.RandomProfile(stealth.WithBrowser("firefox"), stealth.WithOS("linux"))
	s, err := New(WithProfile(p), WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}
	if s.Profile().Browser != "firefox" {
		t.Fatalf("expected firefox, got %s", s.Profile().Browser)
	}
}

func TestSession_Do(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("User-Agent")
		if ua == "" {
			w.WriteHeader(400)
			return
		}
		if _, err := w.Write([]byte(ua)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}

	body, _, status, err := s.Do("GET", server.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	// Should auto-set User-Agent from profile
	if !strings.Contains(string(body), "Mozilla") {
		t.Fatalf("expected Mozilla UA, got: %s", body)
	}
}

func TestSession_RequestCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer server.Close()

	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}

	if s.RequestCount() != 0 {
		t.Fatalf("expected 0 requests, got %d", s.RequestCount())
	}

	for range 5 {
		if _, _, _, err := s.Do("GET", server.URL, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	if s.RequestCount() != 5 {
		t.Fatalf("expected 5 requests, got %d", s.RequestCount())
	}
}

func TestSession_LastUsed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer server.Close()

	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}

	before := time.Now()
	time.Sleep(5 * time.Millisecond)
	if _, _, _, err := s.Do("GET", server.URL, nil, nil); err != nil {
		t.Fatal(err)
	}

	if s.LastUsed().Before(before) {
		t.Fatal("LastUsed should be updated after Do()")
	}
}

func TestSession_Age(t *testing.T) {
	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Millisecond)
	if s.Age() < 5*time.Millisecond {
		t.Fatalf("expected age >= 5ms, got %v", s.Age())
	}
}

func TestSession_IdleTime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer server.Close()

	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := s.Do("GET", server.URL, nil, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if s.IdleTime() < 10*time.Millisecond {
		t.Fatalf("expected idle >= 10ms, got %v", s.IdleTime())
	}
}

func TestSession_ConsistentProfile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte(r.Header.Get("User-Agent"))); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}

	var firstUA string
	for range 5 {
		body, _, _, _ := s.Do("GET", server.URL, nil, nil)
		if firstUA == "" {
			firstUA = string(body)
		} else if string(body) != firstUA {
			t.Fatalf("UA changed across requests: %s vs %s", firstUA, string(body))
		}
	}
}

func TestSession_CustomHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Custom") != "value" {
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(200)
	}))
	defer server.Close()

	s, err := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if err != nil {
		t.Fatal(err)
	}

	_, _, status, err := s.Do("GET", server.URL, map[string]string{"X-Custom": "value"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
}

func TestSession_UniqueIDs(t *testing.T) {
	s1, _ := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	s2, _ := New(WithClientOptions(stealth.WithoutSSRFGuard()))
	if s1.ID == s2.ID {
		t.Fatal("sessions should have unique IDs")
	}
}

// TestNew_BlankProfileUsesDefault: a zero-value BrowserProfile (or a saved
// session whose profile is blank) means "no preference", not a construction
// error.
func TestNew_BlankProfileUsesDefault(t *testing.T) {
	s, err := New(WithProfile(stealth.BrowserProfile{}))
	if err != nil {
		t.Fatalf("New(blank profile): %v", err)
	}
	if s.Profile().TLSProfile == "" || s.Profile().UserAgent == "" {
		t.Fatalf("blank profile not replaced by a complete one: %+v", s.Profile())
	}
}

func TestFileStore_LoadBlankSavedProfile(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blank.json"), []byte(`{"id":"blank","profile":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := store.Load("blank")
	if err != nil {
		t.Fatalf("Load of a session with a blank saved profile: %v", err)
	}
	if s.Profile().TLSProfile == "" {
		t.Fatal("loaded session has an empty TLS profile")
	}
}
