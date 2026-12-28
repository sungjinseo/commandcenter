// Package ldap is a small LDAPv3 client on github.com/go-ldap/ldap/v3: simple
// bind, search, unbind and StartTLS. Each login or check opens one
// short-lived connection; nothing is pooled. The server is untrusted input:
// every operation is bounded by a deadline, one message by maxMessageBytes
// (the decoder's limit) and a search by its entries, references and bytes.
package ldap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	goldap "github.com/go-ldap/ldap/v3"
)

// The decoder refuses a message (and any element in it) declared longer
// than this before reading it, and one of indefinite length once that much
// of it is read. The setting is process-wide: go-ldap is its only user here.
func init() { ber.MaxPacketLengthBytes = maxMessageBytes }

// Result codes used here.
const (
	ResultSuccess             = 0
	ResultSizeLimitExceeded   = 4
	ResultInvalidCredentials  = 49
	ResultUnwillingToPerform  = 53
	maxEntries                = 2 // the search size limit: two is enough to detect ambiguity
	defaultTimeout            = 5 * time.Second
	searchTimeLimitSeconds    = 10
	maxMessagesPerSearchReply = 64 // references + done, beyond the entries the size limit allows; a server may not stream forever
)

// ErrInvalidCredentials is a bind refused with invalidCredentials (49).
var ErrInvalidCredentials = errors.New("ldap: invalid credentials")

// ResultError is a non-success LDAP result.
type ResultError struct {
	Op         string
	Code       int64
	Diagnostic string
}

func (e *ResultError) Error() string {
	msg := fmt.Sprintf("ldap %s failed: result code %d", e.Op, e.Code)
	if e.Diagnostic != "" {
		msg += " (" + truncate(e.Diagnostic, 200) + ")"
	}
	return msg
}

func (e *ResultError) Is(target error) bool {
	return target == ErrInvalidCredentials && e.Code == ResultInvalidCredentials
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// Entry is one search result. Attribute names are lower-cased.
type Entry struct {
	DN    string
	Attrs map[string][]string
}

// First returns the first value of attr, or "".
func (e Entry) First(attr string) string {
	if v := e.Attrs[strings.ToLower(attr)]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// DialOptions describe how to reach the server.
type DialOptions struct {
	URL                string // ldap://host[:389] or ldaps://host[:636]
	StartTLS           bool   // only with ldap://
	InsecureSkipVerify bool
	Timeout            time.Duration // per operation; 0 means 5s
	RootCAs            *x509.CertPool
}

// maxConns bounds the LDAP connections open at once in the process. go-ldap
// decodes a whole message before the bounds of an entry apply, and a hostile
// directory can make one connection hold some 400 MB within its byte budget:
// with this, all of them together hold at most maxConns times that.
const maxConns = 4

// connSlots holds a token for every open connection (Dial to Close).
var connSlots = make(chan struct{}, maxConns)

// Conn is one LDAP connection. It is not safe for concurrent use.
type Conn struct {
	release func() // gives back the connection slot; once
	raw     *meter // the TCP connection under any TLS: its deadline and byte budget bound each operation
	lc      *goldap.Conn
	timeout time.Duration
	host    string
	ctx     context.Context
	stop    func() bool
}

// parseURL returns the scheme, host name and host:port of an LDAP URL.
func parseURL(raw string) (scheme, host, addr string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", "", fmt.Errorf("ldap: invalid URL")
	}
	scheme = strings.ToLower(u.Scheme)
	port := u.Port()
	switch scheme {
	case "ldap":
		if port == "" {
			port = "389"
		}
	case "ldaps":
		if port == "" {
			port = "636"
		}
	default:
		return "", "", "", fmt.Errorf("ldap: URL scheme must be ldap or ldaps")
	}
	host = u.Hostname()
	return scheme, host, net.JoinHostPort(host, port), nil
}

// Dial connects to the server. For ldaps:// the TLS handshake is part of
// the dial; StartTLS is a separate call. ctx cancels any later operation too.
func Dial(ctx context.Context, o DialOptions) (*Conn, error) {
	scheme, host, addr, err := parseURL(o.URL)
	if err != nil {
		return nil, err
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	select { // a free slot, or the caller's end: waiting is not a failure of its own
	case connSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("ldap: %w", ctx.Err())
	}
	release := sync.OnceFunc(func() { <-connSlots })
	d := net.Dialer{Timeout: timeout}
	tcp, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		release()
		return nil, fmt.Errorf("ldap: connect to %s: %w", addr, err)
	}
	raw := &meter{Conn: tcp}
	raw.budget(opBytes)
	var nc net.Conn = raw
	if scheme == "ldaps" {
		tc := tls.Client(raw, tlsConfig(host, o))
		raw.SetDeadline(time.Now().Add(timeout))
		if err := tc.HandshakeContext(ctx); err != nil {
			raw.Close()
			release()
			return nil, fmt.Errorf("ldap: TLS handshake with %s: %w", addr, err)
		}
		raw.SetDeadline(time.Time{}) // go-ldap reads from now on: no deadline until an operation sets one
		nc = tc
	}
	c := &Conn{raw: raw, timeout: timeout, host: host, release: release}
	c.watch(ctx)
	c.lc = goldap.NewConn(nc, scheme == "ldaps")
	c.lc.SetTimeout(timeout)
	c.lc.Start()
	return c, nil
}

// watch makes ctx's end break any blocked read or write.
func (c *Conn) watch(ctx context.Context) {
	if c.stop != nil {
		c.stop()
	}
	raw := c.raw
	c.ctx, c.stop = ctx, context.AfterFunc(ctx, func() { raw.SetDeadline(time.Unix(1, 0)) })
}

// begin bounds the next operation by the timeout and by the bytes it may
// read (opBytes, or maxSearchBytes for a search).
func (c *Conn) begin(bytes int64) error {
	c.raw.budget(bytes)
	c.raw.SetDeadline(time.Now().Add(c.timeout))
	if err := c.ctx.Err(); err != nil { // the new deadline replaced the one watch set when ctx ended
		c.raw.SetDeadline(time.Unix(1, 0))
		return fmt.Errorf("ldap: %w", err)
	}
	return nil
}

// end lifts the deadline of an operation that is over: go-ldap keeps reading
// between operations, and an expired deadline would end the connection.
func (c *Conn) end() {
	c.raw.SetDeadline(time.Time{})
	if c.ctx.Err() != nil {
		c.raw.SetDeadline(time.Unix(1, 0))
	}
}

// fail turns an error of go-ldap into ours: a result the server sent is a
// *ResultError; go-ldap's own codes (network, timeout, decoding) are not.
func (c *Conn) fail(op string, err error) error {
	if cerr := c.ctx.Err(); cerr != nil {
		return fmt.Errorf("ldap: %w", cerr)
	}
	if err := c.raw.overrun(); err != nil {
		return err
	}
	var le *goldap.Error
	if errors.As(err, &le) {
		if le.ResultCode < goldap.ErrorNetwork || le.ResultCode > goldap.ErrorEmptyPassword {
			re := &ResultError{Op: op, Code: int64(le.ResultCode)}
			if le.Err != nil {
				re.Diagnostic = le.Err.Error()
			}
			return re
		}
		if le.Err != nil {
			err = le.Err
		}
	}
	return fmt.Errorf("ldap %s: %w", op, err)
}

func tlsConfig(host string, o DialOptions) *tls.Config {
	return &tls.Config{ServerName: host, InsecureSkipVerify: o.InsecureSkipVerify, RootCAs: o.RootCAs,
		MinVersion: tls.VersionTLS12}
}

// Close sends an UnbindRequest (best effort), closes the connection and
// frees its slot.
func (c *Conn) Close() error {
	defer c.release()
	if c.stop != nil {
		c.stop()
	}
	c.raw.SetDeadline(time.Now().Add(time.Second))
	c.lc.Unbind() // closes too; fails only when the connection is already closed
	return c.lc.Close()
}

// StartTLS upgrades a plain connection. After an error the connection is of
// no further use (go-ldap has stopped reading it): close it.
func (c *Conn) StartTLS(ctx context.Context, o DialOptions) error {
	c.watch(ctx)
	if err := c.begin(opBytes); err != nil {
		return err
	}
	defer c.end()
	if err := c.lc.StartTLS(tlsConfig(c.host, o)); err != nil {
		return c.fail("StartTLS", err)
	}
	return nil
}

// Bind performs a simple bind. An empty password is refused here: servers
// treat it as an unauthenticated bind that "succeeds" (RFC 4513 5.1.2).
func (c *Conn) Bind(dn, password string) error {
	if password == "" {
		return ErrInvalidCredentials
	}
	return c.bind(&goldap.SimpleBindRequest{Username: dn, Password: password})
}

// anonymous binds back to anonymous (RFC 4513 5.1.1), which Bind refuses for a mistake.
func (c *Conn) anonymous() error {
	return c.bind(&goldap.SimpleBindRequest{AllowEmptyPassword: true})
}

func (c *Conn) bind(req *goldap.SimpleBindRequest) error {
	if err := c.begin(opBytes); err != nil {
		return err
	}
	defer c.end()
	if _, err := c.lc.SimpleBind(req); err != nil {
		return c.fail("bind", err)
	}
	return nil
}

// SearchRequest is a whole-subtree search.
type SearchRequest struct {
	BaseDN     string
	OneLevel   bool   // the direct children of BaseDN, not its whole subtree
	Filter     string // RFC 4515; checked with CheckFilter
	Attributes []string
	SizeLimit  int
}

// Search runs a whole-subtree search and returns the entries. A result of
// sizeLimitExceeded still returns the entries received, with the error. The
// results are taken one at a time, and the search stops at the first that
// goes past a bound: SizeLimit entries (whatever the server does with the
// limit), maxMessagesPerSearchReply more results, maxSearchBytes read from
// the connection, and per entry maxAttrsPerEntry attributes and
// maxValuesPerAttr values of one attribute, requested or not.
func (c *Conn) Search(req SearchRequest) ([]Entry, error) {
	if err := CheckFilter(req.Filter); err != nil {
		return nil, err
	}
	var attrs []string
	want := map[string]bool{}
	for _, a := range req.Attributes {
		if a != "" {
			want[strings.ToLower(a)] = true
			attrs = append(attrs, a)
		}
	}
	scope := goldap.ScopeWholeSubtree
	if req.OneLevel {
		scope = goldap.ScopeSingleLevel
	}
	if err := c.begin(maxSearchBytes); err != nil {
		return nil, err
	}
	defer c.end()
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel() // stops go-ldap's reading of the results when one is past a bound
	res := c.lc.SearchAsync(ctx, goldap.NewSearchRequest(req.BaseDN, scope, goldap.NeverDerefAliases,
		req.SizeLimit, searchTimeLimitSeconds, false, req.Filter, attrs, nil), 0)
	var out []Entry
	for i := 0; res.Next(); i++ {
		if i == req.SizeLimit+maxMessagesPerSearchReply {
			return nil, errors.New("ldap: too many search responses")
		}
		le := res.Entry()
		if le == nil {
			continue // a reference (not followed) or controls
		}
		e, err := entry(le, want)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		if req.SizeLimit > 0 && len(out) > req.SizeLimit {
			return out, &ResultError{Op: "search", Code: ResultSizeLimitExceeded}
		}
	}
	if err := c.ctx.Err(); err != nil { // go-ldap ends a cancelled search without an error
		return nil, fmt.Errorf("ldap: %w", err)
	}
	if err := res.Err(); err != nil {
		err = c.fail("search", err)
		var re *ResultError
		if errors.As(err, &re) {
			return out, err
		}
		return nil, err
	}
	return out, nil
}

// Bounds of what the server sends.
const (
	maxAttrsPerEntry = 64
	maxValuesPerAttr = 1024
	maxMessageBytes  = 1 << 20             // one LDAPMessage
	maxSearchBytes   = 4 << 20             // read from the connection during one search
	opBytes          = 2 * maxMessageBytes // read during any other operation
)

// entry converts a go-ldap entry, keeping only the attributes in want
// (lower-cased; all when want is empty). It refuses more than
// maxAttrsPerEntry attributes or maxValuesPerAttr values of one attribute,
// requested or not.
func entry(le *goldap.Entry, want map[string]bool) (Entry, error) {
	if len(le.Attributes) > maxAttrsPerEntry {
		return Entry{}, fmt.Errorf("ldap: entry has more than %d attributes", maxAttrsPerEntry)
	}
	e := Entry{DN: le.DN, Attrs: map[string][]string{}}
	for _, a := range le.Attributes {
		key := strings.ToLower(a.Name)
		if len(a.Values) > maxValuesPerAttr {
			return Entry{}, fmt.Errorf("ldap: attribute %.64q has more than %d values", key, maxValuesPerAttr)
		}
		if len(want) == 0 || want[key] {
			e.Attrs[key] = append(e.Attrs[key], a.Values...)
		}
	}
	return e, nil
}

// meter is the TCP connection, counting what is read from it against the
// budget of the operation under way. go-ldap reads ahead of what it hands
// out; past the budget, a read fails, and with it the connection.
type meter struct {
	net.Conn
	mu     sync.Mutex
	left   int64
	limit  int64
	failed error
}

func (m *meter) budget(n int64) {
	m.mu.Lock()
	m.left, m.limit = n, n
	m.mu.Unlock()
}

func (m *meter) Read(b []byte) (int, error) {
	n, err := m.Conn.Read(b)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed != nil {
		return 0, m.failed
	}
	if m.left -= int64(n); m.left < 0 {
		m.failed = fmt.Errorf("ldap: the server sent over %d bytes for one operation", m.limit)
		return 0, m.failed
	}
	return n, err
}

// overrun returns the error of a read past the budget, if one was.
func (m *meter) overrun() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failed
}
