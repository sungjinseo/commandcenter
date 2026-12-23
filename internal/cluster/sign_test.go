package cluster

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	s, err := NewSigner(secret)
	if err != nil {
		t.Fatal(err)
	}
	signed := func() *http.Request {
		r := httptest.NewRequest(http.MethodPut, "http://node-b:8082/cluster/blobs/ab%2Fcd?store=default", nil)
		s.Sign(r, "replica-a", "replica-b")
		return r
	}

	from, err := s.Verify(signed(), time.Now(), "replica-b")
	if err != nil || from != "replica-a" {
		t.Fatalf("Verify = %q, %v; want replica-a", from, err)
	}
	for _, skew := range []time.Duration{4 * time.Minute, -4 * time.Minute} {
		if _, err := s.Verify(signed(), time.Now().Add(skew), "replica-b"); err != nil {
			t.Errorf("skew %v: %v", skew, err)
		}
	}
	for _, skew := range []time.Duration{6 * time.Minute, -6 * time.Minute} {
		if _, err := s.Verify(signed(), time.Now().Add(skew), "replica-b"); !errors.Is(err, ErrExpired) {
			t.Errorf("skew %v: %v; want ErrExpired", skew, err)
		}
	}

	for name, change := range map[string]func(*http.Request){
		"path":   func(r *http.Request) { r.URL.Path, r.URL.RawPath = "/cluster/blobs/other", "" },
		"query":  func(r *http.Request) { r.URL.RawQuery = "store=other" },
		"method": func(r *http.Request) { r.Method = http.MethodDelete },
		"from":   func(r *http.Request) { r.Header.Set("X-CC-Cluster-From", "replica-c") },
		"to":     func(r *http.Request) { r.Header.Set("X-CC-Cluster-To", "replica-c") },
		"time": func(r *http.Request) {
			r.Header.Set("X-CC-Cluster-Time", r.Header.Get("X-CC-Cluster-Time")+"0")
		},
		"signature": func(r *http.Request) { r.Header.Set("X-CC-Cluster-Sig", "00") },
	} {
		r := signed()
		change(r)
		if from, err := s.Verify(r, time.Now(), "replica-b"); !errors.Is(err, ErrBadSignature) || from != "" {
			t.Errorf("changed %s: Verify = %q, %v; want ErrBadSignature", name, from, err)
		}
	}

	if from, err := s.Verify(signed(), time.Now(), "replica-a"); !errors.Is(err, ErrWrongTarget) || from != "" {
		t.Errorf("request for another replica: %q, %v; want ErrWrongTarget", from, err)
	}
	// Retargeting a captured request must not work either.
	retargeted := signed()
	retargeted.Header.Set("X-CC-Cluster-To", "replica-c")
	if _, err := s.Verify(retargeted, time.Now(), "replica-c"); !errors.Is(err, ErrBadSignature) {
		t.Errorf("retargeted request: %v; want ErrBadSignature", err)
	}

	unsigned := httptest.NewRequest(http.MethodGet, "/cluster/blobs", nil)
	if _, err := s.Verify(unsigned, time.Now(), "replica-b"); !errors.Is(err, ErrUnsigned) {
		t.Errorf("unsigned request: %v; want ErrUnsigned", err)
	}

	stranger, err := NewSigner([]byte("another secret key, also 32 byte"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stranger.Verify(signed(), time.Now(), "replica-b"); !errors.Is(err, ErrBadSignature) {
		t.Errorf("another secret key: %v; want ErrBadSignature", err)
	}
	if _, err := NewSigner(nil); err == nil {
		t.Error("NewSigner accepted an empty secret key")
	}
}

// The signature is a protocol between nodes that may run different versions.
func TestSignFormat(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	s, err := NewSigner(secret)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "http://node-b:8082/a%2Fb?x=1&y=%20", nil)
	s.Sign(r, "replica-a", "replica-b")

	key, err := hkdf.Key(sha256.New, secret, nil, "commandcenter cluster v1", 32)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("GET\n/a%2Fb?x=1&y=%20\n" + r.Header.Get("X-CC-Cluster-Time") + "\nreplica-a\nreplica-b"))
	if got, want := r.Header.Get("X-CC-Cluster-Sig"), hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Errorf("signature = %s, want %s", got, want)
	}
}

// What a client signs is what a server sees after the request crossed the wire.
func TestSignVerifyOverHTTP(t *testing.T) {
	s, err := NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.Verify(r, time.Now(), "replica-b"); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	for _, path := range []string{"", "/", "/a%2Fb/c%20d", "/a b?q=%2F&q=+", "/x?"} {
		r, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.Sign(r, "replica-a", "replica-b")
		res, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Errorf("%q: status %d", path, res.StatusCode)
		}
	}
}
