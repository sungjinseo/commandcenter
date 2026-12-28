package cluster

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// FuzzClusterVerify sends arbitrary cluster headers: only those signed with
// the cluster's key, for this replica and in time, may pass. scripts/fuzz.sh
// runs it.
func FuzzClusterVerify(f *testing.F) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	s, err := NewSigner(secret)
	if err != nil {
		f.Fatal(err)
	}
	// The signature computed apart from Signer, as in TestSignFormat.
	key, err := hkdf.Key(sha256.New, secret, nil, "commandcenter cluster v1", 32)
	if err != nil {
		f.Fatal(err)
	}
	sign := func(at, from, to string) []byte {
		m := hmac.New(sha256.New, key)
		m.Write([]byte("GET\n/cluster/blobs/ab%2Fcd?store=default\n" + at + "\n" + from + "\n" + to))
		return m.Sum(nil)
	}
	now := time.Unix(1_800_000_000, 0)
	at := strconv.FormatInt(now.Unix(), 10)
	valid := hex.EncodeToString(sign(at, "replica-a", "replica-b"))
	f.Add(at, "replica-a", "replica-b", valid)
	f.Add(at, "replica-c", "replica-b", valid)
	f.Add(at, "replica-a", "replica-c", hex.EncodeToString(sign(at, "replica-a", "replica-c")))
	f.Add("0", "replica-a", "replica-b", hex.EncodeToString(sign("0", "replica-a", "replica-b")))
	f.Add(at, "replica-a", "replica-b", "00")
	f.Add("", "", "", "")

	f.Fuzz(func(t *testing.T, at, from, to, sig string) {
		start := time.Now()
		r := httptest.NewRequest(http.MethodGet, "/cluster/blobs/ab%2Fcd?store=default", nil)
		r.Header.Set("X-CC-Cluster-Time", at)
		r.Header.Set("X-CC-Cluster-From", from)
		r.Header.Set("X-CC-Cluster-To", to)
		r.Header.Set("X-CC-Cluster-Sig", sig)
		got, err := s.Verify(r, now, "replica-b")
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("one input took %v", d)
		}
		if err != nil {
			if got != "" {
				t.Fatalf("refused (%v) but returned the sender %q", err, got)
			}
			return
		}
		if mac, err := hex.DecodeString(sig); err != nil || !hmac.Equal(mac, sign(at, from, to)) {
			t.Fatalf("accepted a request not signed with the key: at %q from %q to %q sig %q", at, from, to, sig)
		}
		sec, err := strconv.ParseInt(at, 10, 64)
		if err != nil || now.Sub(time.Unix(sec, 0)).Abs() > 5*time.Minute || to != "replica-b" || got != from {
			t.Fatalf("accepted at %q from %q to %q as %q", at, from, to, got)
		}
	})
}
