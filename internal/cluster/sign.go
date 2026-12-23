package cluster

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"
)

const (
	headerTime = "X-CC-Cluster-Time" // Unix seconds
	headerFrom = "X-CC-Cluster-From" // replica ID of the sender
	headerTo   = "X-CC-Cluster-To"   // replica ID of the receiver
	headerSig  = "X-CC-Cluster-Sig"  // hex HMAC-SHA256

	keyInfo = "commandcenter cluster v1"
	// maxSkew bounds both the clock difference between nodes and the time a
	// captured request can be replayed to the replica it was signed for.
	maxSkew = 5 * time.Minute
)

var (
	// ErrUnsigned reports a request that lacks the cluster headers.
	ErrUnsigned = errors.New("cluster: request is not signed")
	// ErrBadSignature reports a signature that does not match the request.
	ErrBadSignature = errors.New("cluster: bad request signature")
	// ErrWrongTarget reports a signed request meant for another replica.
	ErrWrongTarget = errors.New("cluster: request signed for another replica")
	// ErrExpired reports a signed request whose time is outside the window.
	ErrExpired = errors.New("cluster: request time outside the allowed window")
)

// Signer signs and verifies requests between nodes that share a secret key.
//
// Neither the Host header nor the body is signed: a forwarded request keeps
// the Host its client sent, a blob body is checked against its sha256,
// and a forwarded request is authenticated by the node that owns it as usual.
type Signer struct {
	key []byte
}

// NewSigner derives the cluster signing key from secretKey.
func NewSigner(secretKey []byte) (*Signer, error) {
	if len(secretKey) == 0 {
		return nil, errors.New("cluster: a secret key is required")
	}
	key, err := hkdf.Key(sha256.New, secretKey, nil, keyInfo, sha256.Size)
	if err != nil {
		return nil, err
	}
	return &Signer{key: key}, nil
}

// Sign adds the headers that identify r as sent by the replica from to the
// replica to.
func (s *Signer) Sign(r *http.Request, from, to string) {
	at := strconv.FormatInt(time.Now().Unix(), 10)
	r.Header.Set(headerTime, at)
	r.Header.Set(headerFrom, from)
	r.Header.Set(headerTo, to)
	r.Header.Set(headerSig, hex.EncodeToString(s.mac(r, at, from, to)))
}

// Verify checks that r was signed with the same secret key, for the replica
// self, within maxSkew of now, and returns the sending replica.
func (s *Signer) Verify(r *http.Request, now time.Time, self string) (from string, err error) {
	at, from, to := r.Header.Get(headerTime), r.Header.Get(headerFrom), r.Header.Get(headerTo)
	sig := r.Header.Get(headerSig)
	if at == "" || from == "" || to == "" || sig == "" {
		return "", ErrUnsigned
	}
	got, err := hex.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(r, at, from, to)) {
		return "", ErrBadSignature
	}
	if to != self {
		return "", ErrWrongTarget
	}
	sec, err := strconv.ParseInt(at, 10, 64)
	if err != nil || now.Sub(time.Unix(sec, 0)).Abs() > maxSkew {
		return "", ErrExpired
	}
	return from, nil
}

// mac covers method, path and query, time, sender and receiver, one per line.
func (s *Signer) mac(r *http.Request, at, from, to string) []byte {
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/" // what the server receives
	}
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(r.Method + "\n" + path + "?" + r.URL.RawQuery + "\n" + at + "\n" + from + "\n" + to))
	return m.Sum(nil)
}
