package stealth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStdBackend_Do(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte(r.Header.Get("User-Agent"))); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard(), WithStdHTTP())
	if err != nil {
		t.Fatal(err)
	}

	body, _, status, err := client.Do("GET", server.URL, map[string]string{"user-agent": "test-agent"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	if string(body) != "test-agent" {
		t.Fatalf("expected test-agent, got %q", string(body))
	}
}

func TestStdBackend_Post(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		buf := make([]byte, 1024)
		n, _ := r.Body.Read(buf)
		if _, err := w.Write(buf[:n]); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard(), WithStdHTTP())
	if err != nil {
		t.Fatal(err)
	}

	body, _, status, err := client.Do("POST", server.URL, nil, strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	if string(body) != "hello" {
		t.Fatalf("expected 'hello', got %q", string(body))
	}
}

func TestStdBackend_Cookies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("session"); err == nil {
			if _, err := w.Write([]byte(c.Value)); err != nil {
				t.Errorf("write response: %v", err)
			}
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc123"})
		w.WriteHeader(200)
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard(), WithStdHTTP())
	if err != nil {
		t.Fatal(err)
	}

	// First request sets the cookie
	if _, _, _, err := client.Do("GET", server.URL, nil, nil); err != nil {
		t.Fatal(err)
	}

	// Second request sends it back
	body, _, _, _ := client.Do("GET", server.URL, nil, nil)
	if string(body) != "abc123" {
		t.Fatalf("expected cookie value abc123, got %q", string(body))
	}

	// GetCookieValue should find it
	v := client.GetCookieValue(server.URL, "session")
	if v != "abc123" {
		t.Fatalf("expected GetCookieValue=abc123, got %q", v)
	}
}

func TestStdBackend_NoRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		if _, err := w.Write([]byte("reached")); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	// Default: no redirects
	client, err := NewClient(WithoutSSRFGuard(), WithStdHTTP())
	if err != nil {
		t.Fatal(err)
	}

	_, _, status, err := client.Do("GET", server.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != 302 {
		t.Fatalf("expected 302, got %d", status)
	}
}

func TestStdBackend_FollowRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		if _, err := w.Write([]byte("reached")); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard(), WithStdHTTP(), WithFollowRedirects())
	if err != nil {
		t.Fatal(err)
	}

	body, _, status, err := client.Do("GET", server.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	if string(body) != "reached" {
		t.Fatalf("expected 'reached', got %q", string(body))
	}
}

func TestStdBackend_WithMiddleware(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Injected") != "yes" {
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(200)
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard(), WithStdHTTP())
	if err != nil {
		t.Fatal(err)
	}

	client.Use(func(next Handler) Handler {
		return func(req *Request) (*Response, error) {
			if req.Headers == nil {
				req.Headers = make(map[string]string)
			}
			req.Headers["X-Injected"] = "yes"
			return next(req)
		}
	})

	_, _, status, err := client.Do("GET", server.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
}

func TestCustomBackend(t *testing.T) {
	// Test WithBackend with a custom factory
	customFactory := func(cfg BackendConfig) (HTTPDoer, error) {
		return newStdBackend(cfg)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte("custom")); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard(), WithBackend(customFactory))
	if err != nil {
		t.Fatal(err)
	}

	body, _, _, err := client.Do("GET", server.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "custom" {
		t.Fatalf("expected 'custom', got %q", string(body))
	}
}

func TestTLSProfileConstants(t *testing.T) {
	// Verify all profile constants map to valid bogdanfinn profiles
	profiles := []TLSProfile{
		ProfileChrome131, ProfileChrome133,
		ProfileChrome144, ProfileChrome146,
		ProfileChrome150, ProfileChrome152, ProfileChrome156,
		ProfileFirefox133, ProfileFirefox148, ProfileBrave146,
		ProfileSafari16, ProfileSafariIOS18, ProfileSafariIOS17, ProfileSafariIOS26,
	}
	for _, p := range profiles {
		mapped, err := mapTLSProfile(p)
		if err != nil {
			t.Fatalf("mapTLSProfile(%s): %v", p, err)
		}
		if mapped.GetClientHelloStr() == "" {
			t.Errorf("profile %s mapped to empty client hello", p)
		}
	}
}

// TestTLSProfile_NewChromeMapsToCorrectBogdanfinnProfile verifies the new
// Chrome 144/146 constants resolve to the matching bogdanfinn profile THROUGH
// the existing mapTLSProfile (not a re-implemented map), by comparing the
// resolved ClientHello version string.
func TestTLSProfile_NewChromeMapsToCorrectBogdanfinnProfile(t *testing.T) {
	tests := []struct {
		goStealthProfile TLSProfile
		wantVersion      string
	}{
		{ProfileChrome144, "144"},
		{ProfileChrome146, "146"},
		{ProfileChrome150, "150"},
		{ProfileChrome152, "152"},
	}
	for _, tt := range tests {
		mapped, err := mapTLSProfile(tt.goStealthProfile)
		if err != nil {
			t.Fatalf("mapTLSProfile(%s): %v", tt.goStealthProfile, err)
		}
		got := mapped.GetClientHelloStr()
		// bogdanfinn encodes the version in the ClientHello "Version" field,
		// surfaced via GetClientHelloStr as "Chrome/<version>".
		if !strings.Contains(got, "Chrome") || !strings.Contains(got, tt.wantVersion) {
			t.Errorf("mapTLSProfile(%q) = %q, want a Chrome profile with version %q",
				tt.goStealthProfile, got, tt.wantVersion)
		}
	}
}

// TestUnmappedTLSProfileFailsLoudly: a non-empty TLSProfile with no mapping
// must be an error, never a silent substitution of another browser (it used to
// become Chrome_131). The zero value "" is not a name: it means "use the
// default" and is resolved before the backend is reached.
func TestUnmappedTLSProfileFailsLoudly(t *testing.T) {
	const invented TLSProfile = "unknown_profile"
	if _, err := mapTLSProfile(invented); !errors.Is(err, ErrUnknownTLSProfile) {
		t.Errorf("mapTLSProfile(%q) err = %v, want ErrUnknownTLSProfile", invented, err)
	}
	if _, err := newTLSClientBackend(BackendConfig{Profile: invented, TimeoutSeconds: 5}); !errors.Is(err, ErrUnknownTLSProfile) {
		t.Errorf("newTLSClientBackend(%q) err = %v, want ErrUnknownTLSProfile", invented, err)
	}
	if _, err := NewClient(WithProfile(invented), WithoutSSRFGuard()); !errors.Is(err, ErrUnknownTLSProfile) {
		t.Errorf("NewClient(invented profile) err = %v, want ErrUnknownTLSProfile", err)
	}
}

// TestEmptyTLSProfileMeansDefault: consumers pass the zero value for "no
// preference" (struct-literal accounts, blank saved sessions); that must give
// the default profile, not a construction error.
func TestEmptyTLSProfileMeansDefault(t *testing.T) {
	for name, opts := range map[string][]ClientOption{
		"WithProfile":  {WithProfile("")},
		"WithIdentity": {WithIdentity(BrowserIdentity{})},
	} {
		c, err := NewClient(append(opts, WithoutSSRFGuard())...)
		if err != nil {
			t.Fatalf("%s(\"\"): NewClient error: %v", name, err)
		}
		if got := c.Identity().TLSProfile; got == "" && name == "WithProfile" {
			t.Errorf("%s(\"\"): identity profile empty, want the default", name)
		}
		if name == "WithProfile" && c.Identity().TLSProfile != ProfileChrome156 {
			t.Errorf("%s(\"\"): profile %q, want default %q", name, c.Identity().TLSProfile, ProfileChrome156)
		}
	}
}

func TestBuiltinProfilesUseTLSProfile(t *testing.T) {
	// All builtin profiles should use our TLSProfile constants
	for i, p := range BuiltinProfiles {
		if p.TLSProfile == "" {
			t.Errorf("profile %d has empty TLSProfile", i)
		}
		if _, ok := profileMap[p.TLSProfile]; !ok {
			t.Errorf("profile %d uses unmapped TLSProfile %q", i, p.TLSProfile)
		}
	}
}
