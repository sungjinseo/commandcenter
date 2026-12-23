package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"commandcenter/internal/blob"
)

// Peer is another replica: its ID (what requests to it are signed for) and
// the base URL of its internal API.
type Peer struct{ ID, URL string }

const (
	dialTimeout = 5 * time.Second
	minRate     = 10 << 20 // bytes per second
)

// baseTimeout plus a transfer at minRate bounds every request but a GET of
// a blob, which waits baseTimeout for the response headers; a variable for
// tests.
var baseTimeout = 30 * time.Second

// maxReply bounds a reply read whole (a meta object, an error); a variable
// for tests.
var maxReply = maxMetaBody

// transferTimeout bounds a request that moves size bytes.
func transferTimeout(size int64) time.Duration {
	return baseTimeout + time.Duration(max(size, 0))*time.Second/minRate
}

// Client calls the internal API of other replicas as the replica self.
type Client struct {
	self string
	sig  *Signer
	hc   *http.Client
}

// NewClient returns a client that signs as self; tlsCfg, when not nil,
// configures TLS to peers with https URLs.
func NewClient(self string, sig *Signer, tlsCfg *tls.Config) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // node to node, never through a proxy
	tr.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = dialTimeout
	tr.TLSClientConfig = tlsCfg
	return &Client{self: self, sig: sig, hc: &http.Client{Transport: tr}}
}

// HTTP is the client's transport without a time limit, for Forwarder: a
// forwarded request lasts as long as its client's.
func (c *Client) HTTP() *http.Client { return &http.Client{Transport: c.hc.Transport} }

func storeURL(p Peer, store string) string {
	return strings.TrimRight(p.URL, "/") + "/internal/v1/stores/" + url.PathEscape(store)
}

func blobURL(p Peer, store, sha string) string {
	return storeURL(p, store) + "/blobs/" + url.PathEscape(sha)
}

func metaURL(p Peer, store, key string) string {
	return storeURL(p, store) + "/meta/" + key // meta keys need no escaping
}

// send signs and sends a request to p. The response is the caller's to close.
func (c *Client) send(ctx context.Context, p Peer, method, u string, body io.Reader, hdr http.Header) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if s, ok := body.(sizedReader); ok {
		r.ContentLength = s.n // the transport fails a body of another length
		if s.n == 0 {
			r.Body = http.NoBody
		}
	}
	for k, v := range hdr {
		r.Header[k] = v
	}
	c.sig.Sign(r, c.self, p.ID)
	return c.hc.Do(r)
}

// do sends a request bounded by timeout and returns its status, reading
// and closing the response (at most maxReply bytes); any status not in
// ok is an error.
func (c *Client) do(ctx context.Context, p Peer, timeout time.Duration, method, u string, body io.Reader, hdr http.Header, ok ...int) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.send(ctx, p, method, u, body, hdr)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxReply)+1))
	if err != nil {
		return 0, nil, err
	}
	if len(data) > maxReply {
		return 0, nil, fmt.Errorf("cluster: %s %s on replica %s: response larger than %d bytes", method, u, p.ID, maxReply)
	}
	for _, code := range ok {
		if resp.StatusCode == code {
			return code, data, nil
		}
	}
	return resp.StatusCode, nil, statusErr(p, method, u, resp.StatusCode, data)
}

// statusErr is the error for an unexpected answer, wrapping the blob error
// the server mapped to the status.
func statusErr(p Peer, method, u string, code int, body []byte) error {
	var base error
	switch code {
	case http.StatusNotFound:
		base = blob.ErrNotFound
	case http.StatusUnprocessableEntity:
		base = blob.ErrDigestMismatch
	case http.StatusInsufficientStorage:
		base = blob.ErrDiskFull
	}
	if len(body) > 200 {
		body = body[:200]
	}
	msg := fmt.Sprintf("cluster: %s %s on replica %s: %s: %s", method, u, p.ID, http.StatusText(code), bytes.TrimSpace(body))
	if base == nil {
		return errors.New(msg)
	}
	return fmt.Errorf("%w (%s)", base, msg)
}

// PutBlob sends size bytes of body as blob sha of store to p; the peer
// refuses content that does not hash to sha (blob.ErrDigestMismatch).
func (c *Client) PutBlob(ctx context.Context, p Peer, store, sha string, size int64, body io.Reader) error {
	hdr := http.Header{headerSize: {strconv.FormatInt(size, 10)}}
	_, _, err := c.do(ctx, p, transferTimeout(size), http.MethodPut, blobURL(p, store, sha), sizedReader{body, size}, hdr, http.StatusNoContent)
	return err
}

// sizedReader is a body of n bytes, which NewRequest cannot tell from a
// plain io.Reader: send sets the request's Content-Length to n.
type sizedReader struct {
	io.Reader
	n int64
}

// TouchOrPut refreshes p's copy of blob sha, or sends it from open when p
// has none, or one of another size than size.
func (c *Client) TouchOrPut(ctx context.Context, p Peer, store, sha string, size int64, open func() (io.ReadCloser, error)) error {
	u := blobURL(p, store, sha) + "/touch?size=" + strconv.FormatInt(size, 10)
	code, _, err := c.do(ctx, p, baseTimeout, http.MethodPost, u, nil, nil, http.StatusNoContent, http.StatusNotFound)
	if err != nil || code == http.StatusNoContent {
		return err
	}
	body, err := open()
	if err != nil {
		return err
	}
	defer body.Close()
	return c.PutBlob(ctx, p, store, sha, size, body)
}

// GetBlob reads blob sha of store from p, the byte range rng of it when not
// empty (a single HTTP Range), and returns the body and its length;
// blob.ErrNotFound when p has no copy. The response headers must come
// within baseTimeout; then each read of the body fails when p sends nothing
// for idleTimeout, however long the whole transfer takes, so that a slow
// reader downstream is never cut off.
func (c *Client) GetBlob(ctx context.Context, p Peer, store, sha string, rng string) (io.ReadCloser, int64, error) {
	var hdr http.Header
	want := http.StatusOK
	if rng != "" {
		hdr, want = http.Header{"Range": {rng}}, http.StatusPartialContent
	}
	u := blobURL(p, store, sha)
	body, resp, err := c.stream(ctx, p, u, hdr, want)
	if err != nil {
		return nil, 0, err
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "multipart/") {
		body.Close()
		return nil, 0, fmt.Errorf("cluster: GET %s on replica %s: several ranges in one request are not supported", u, p.ID)
	}
	return body, resp.ContentLength, nil
}

// stream sends a GET to p and returns its body when the status is want:
// the headers must come within baseTimeout, then every read of the body
// within idleTimeout, with no bound on the whole transfer.
func (c *Client) stream(ctx context.Context, p Peer, u string, hdr http.Header, want int) (*idleBody, *http.Response, error) {
	ctx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(nil) }
	timer := time.AfterFunc(baseTimeout, func() { cancelCause(errPeerTimeout) })
	fail := func(err error) (*idleBody, *http.Response, error) {
		timer.Stop()
		cancel()
		if errors.Is(context.Cause(ctx), errPeerTimeout) {
			err = fmt.Errorf("%w: %w", errPeerTimeout, err)
		}
		return nil, nil, err
	}
	resp, err := c.send(ctx, p, http.MethodGet, u, nil, hdr)
	if err != nil {
		return fail(err)
	}
	if resp.StatusCode != want {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
		return fail(statusErr(p, http.MethodGet, u, resp.StatusCode, data))
	}
	timer.Stop()
	return &idleBody{resp.Body, ctx, timer, cancel}, resp, nil
}

// idleTimeout bounds how long a read of a peer's response body may wait
// for the next bytes; a variable for tests.
var idleTimeout = 30 * time.Second

// errPeerTimeout is why GetBlob gave up on a peer that went quiet.
var errPeerTimeout = errors.New("cluster: replica stopped sending")

// Unreachable reports whether err is a request's failure to get an answer
// from the peer at all (refused, reset, timed out, gone quiet), not an
// answer the peer gave.
func Unreachable(err error) bool {
	var ue *url.Error
	return errors.Is(err, errPeerTimeout) || errors.As(err, &ue)
}

// idleBody is a response body whose every Read must make progress within
// idleTimeout: the timer runs only while a Read waits on the peer, never
// while the caller is busy elsewhere.
type idleBody struct {
	io.ReadCloser
	ctx    context.Context
	timer  *time.Timer
	cancel func()
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(idleTimeout)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	if err != nil && err != io.EOF && errors.Is(context.Cause(b.ctx), errPeerTimeout) {
		err = fmt.Errorf("%w: %w", errPeerTimeout, err)
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// StatBlob returns the size and modification time of p's copy of blob sha;
// blob.ErrNotFound when it has none.
func (c *Client) StatBlob(ctx context.Context, p Peer, store, sha string) (blob.Info, error) {
	ctx, cancel := context.WithTimeout(ctx, baseTimeout)
	defer cancel()
	u := blobURL(p, store, sha)
	resp, err := c.send(ctx, p, http.MethodHead, u, nil, nil)
	if err != nil {
		return blob.Info{}, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return blob.Info{}, statusErr(p, http.MethodHead, u, resp.StatusCode, nil)
	}
	ms, err := strconv.ParseInt(resp.Header.Get(headerModTime), 10, 64)
	if err != nil {
		return blob.Info{}, fmt.Errorf("cluster: HEAD %s on replica %s: bad %s", u, p.ID, headerModTime)
	}
	return blob.Info{Size: resp.ContentLength, ModTime: time.UnixMilli(ms)}, nil
}

// RemoveIfOlder removes p's copy of blob sha unless it was modified at or
// after cutoff (to the millisecond), and reports whether p has no copy left.
func (c *Client) RemoveIfOlder(ctx context.Context, p Peer, store, sha string, cutoff time.Time) (removed bool, err error) {
	u := blobURL(p, store, sha) + "?olderThan=" + strconv.FormatInt(cutoff.UnixMilli(), 10)
	code, _, err := c.do(ctx, p, baseTimeout, http.MethodDelete, u, nil, nil, http.StatusNoContent, http.StatusConflict)
	return code == http.StatusNoContent, err
}

// PutMeta stores data as the meta object key of store on p, replacing one
// there. Its sha256 rides in the signed query: the body itself is not signed.
func (c *Client) PutMeta(ctx context.Context, p Peer, store, key string, data []byte) error {
	h := sha256.Sum256(data)
	u := metaURL(p, store, key) + "?sha256=" + hex.EncodeToString(h[:])
	_, _, err := c.do(ctx, p, transferTimeout(int64(len(data))), http.MethodPut, u, bytes.NewReader(data), nil, http.StatusNoContent)
	return err
}

// GetMeta reads the meta object key of store on p; blob.ErrNotFound when
// there is none.
func (c *Client) GetMeta(ctx context.Context, p Peer, store, key string) ([]byte, error) {
	_, data, err := c.do(ctx, p, transferTimeout(maxMetaBody), http.MethodGet, metaURL(p, store, key), nil, nil, http.StatusOK)
	return data, err
}

// ListMeta calls fn with the key of every meta object of store on p that
// starts with prefix, in lexical order, until fn returns an error. The
// listing streams: fn may have seen some keys before an error ends it, and
// a listing cut short is an error, never a shorter list.
func (c *Client) ListMeta(ctx context.Context, p Peer, store, prefix string, fn func(key string) error) error {
	u := storeURL(p, store) + "/meta?prefix=" + url.QueryEscape(prefix)
	body, _, err := c.stream(ctx, p, u, nil, http.StatusOK)
	if err != nil {
		return err
	}
	defer body.Close()
	in := &budgetReader{r: body}
	dec := json.NewDecoder(in)
	bad := func(err error) error {
		return fmt.Errorf("cluster: meta listing from replica %s: %w", p.ID, err)
	}
	for _, want := range []json.Token{json.Delim('{'), "keys", json.Delim('[')} {
		if tok, err := dec.Token(); err != nil || tok != want {
			return bad(fmt.Errorf("want %v, got %v (%v)", want, tok, err))
		}
	}
	for dec.More() {
		in.n = 0
		tok, err := dec.Token()
		if err != nil {
			return bad(err)
		}
		key, ok := tok.(string)
		if !ok || len(key) > maxMetaKey {
			return bad(fmt.Errorf("bad key %.64v", tok))
		}
		if err := fn(key); err != nil {
			return err
		}
	}
	for _, want := range []json.Token{json.Delim(']'), json.Delim('}')} {
		if tok, err := dec.Token(); err != nil || tok != want {
			return bad(fmt.Errorf("want %v, got %v (%v)", want, tok, err))
		}
	}
	return nil
}

// maxMetaKey is the longest meta key (blob's validMetaPrefix).
const maxMetaKey = 1024

// keyBudget bounds the bytes a meta listing may send for one key, the
// decoder's read-ahead included, so that one huge token cannot fill memory.
var keyBudget = 1 << 20

// budgetReader fails once more than keyBudget bytes are read since n was
// last reset.
type budgetReader struct {
	r io.Reader
	n int
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if b.n >= keyBudget {
		return 0, errors.New("meta listing entry too long")
	}
	if len(p) > keyBudget-b.n {
		p = p[:keyBudget-b.n]
	}
	n, err := b.r.Read(p)
	b.n += n
	return n, err
}

// RemoveMeta deletes the meta object key of store on p; a missing one is
// not an error.
func (c *Client) RemoveMeta(ctx context.Context, p Peer, store, key string) error {
	_, _, err := c.do(ctx, p, baseTimeout, http.MethodDelete, metaURL(p, store, key), nil, nil, http.StatusNoContent)
	return err
}
