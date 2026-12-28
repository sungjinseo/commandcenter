// Package ldaptest is an in-process fake LDAP server for tests, on the BER
// codec of go-ldap (github.com/go-asn1-ber/asn1-ber). It speaks simple bind,
// search with and/or/not, equality and presence filters, unbind and StartTLS.
//
// Like real servers, it accepts a bind with an empty password as an
// unauthenticated bind, so tests can prove the client never sends one.
package ldaptest

import (
	"bufio"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	goldap "github.com/go-ldap/ldap/v3"
)

// Entry is a directory entry. Password, when set, is its bind password.
type Entry struct {
	DN       string
	Password string
	Attrs    map[string][]string
}

// Server is a running fake.
type Server struct {
	ln net.Listener

	// TLS, when set before connections arrive, enables StartTLS.
	TLS *tls.Config

	mu       sync.Mutex
	entries  []Entry
	down     bool
	notice   bool
	hook     func(base string) int64
	mangle   func(msg *ber.Packet) []byte
	filters  []string
	as       []string
	binds    atomic.Int64
	dials    atomic.Int64
	searches atomic.Int64
	conns    sync.WaitGroup
}

// New starts a fake on 127.0.0.1; it stops when the test ends. implicitTLS
// (non-nil) serves ldaps://.
func New(t testing.TB, implicitTLS *tls.Config) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if implicitTLS != nil {
		ln = tls.NewListener(ln, implicitTLS)
	}
	s := &Server{ln: ln}
	go s.accept()
	t.Cleanup(func() {
		ln.Close()
		s.conns.Wait()
	})
	return s
}

// URL is ldap://127.0.0.1:port (scheme as given).
func (s *Server) URL(scheme string) string { return scheme + "://" + s.ln.Addr().String() }

// Add stores an entry (replacing one with the same DN).
func (s *Server) Add(e Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.entries {
		if strings.EqualFold(s.entries[i].DN, e.DN) {
			s.entries[i] = e
			return
		}
	}
	s.entries = append(s.entries, e)
}

// Remove deletes the entry with dn.
func (s *Server) Remove(dn string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.entries[:0]
	for _, e := range s.entries {
		if !strings.EqualFold(e.DN, dn) {
			out = append(out, e)
		}
	}
	s.entries = out
}

// SetNoticeOnSearch makes the server answer every search with a notice of
// disconnection (message id 0) and close the connection.
func (s *Server) SetNoticeOnSearch(on bool) {
	s.mu.Lock()
	s.notice = on
	s.mu.Unlock()
}

// SetSearchHook runs hook before a search is served, with the search's base.
// A result code it returns (0 or more) answers the search; a negative one lets
// the search run. It may wait, as a slow server does.
func (s *Server) SetSearchHook(hook func(base string) int64) {
	s.mu.Lock()
	s.hook = hook
	s.mu.Unlock()
}

// SetMangle makes the server send mangle(reply) in place of every reply it
// would send: a broken server. nil restores the replies.
func (s *Server) SetMangle(mangle func(reply *ber.Packet) []byte) {
	s.mu.Lock()
	s.mangle = mangle
	s.mu.Unlock()
}

// SetDown makes the server drop every new connection at once (an outage).
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

// Dials counts accepted connections, including those dropped while down.
func (s *Server) Dials() int64 { return s.dials.Load() }

// Binds and Searches count the operations served.
func (s *Server) Binds() int64    { return s.binds.Load() }
func (s *Server) Searches() int64 { return s.searches.Load() }

// Filters returns the decoded search filters received, in order.
func (s *Server) Filters() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.filters...)
}

// SearchedAs returns who each search was bound as, in order: "" is anonymous.
func (s *Server) SearchedAs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.as...)
}

func (s *Server) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.dials.Add(1)
		s.mu.Lock()
		down := s.down
		s.mu.Unlock()
		if down {
			c.Close()
			continue
		}
		s.conns.Add(1)
		go func() {
			defer s.conns.Done()
			defer c.Close()
			s.serve(c)
		}()
	}
}

// Message returns the encoded LDAPMessage of op with id.
func Message(id int64, op *ber.Packet) []byte {
	return message(id, op).Bytes()
}

func message(id int64, op *ber.Packet) *ber.Packet {
	m := ber.NewSequence("LDAPMessage")
	m.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, "id"))
	m.AppendChild(op)
	return m
}

// Result is an LDAPResult of the application tag op (a bind, search done or
// extended response) with code.
func Result(op ber.Tag, code int64, diagnostic string) *ber.Packet {
	p := ber.Encode(ber.ClassApplication, ber.TypeConstructed, op, nil, "result")
	p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, code, "code"))
	p.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	p.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, diagnostic, "diagnostic"))
	return p
}

// SearchEntry is a SearchResultEntry of dn with attributes (Attribute).
func SearchEntry(dn string, attrs ...*ber.Packet) *ber.Packet {
	p := ber.Encode(ber.ClassApplication, ber.TypeConstructed, goldap.ApplicationSearchResultEntry, nil, "entry")
	p.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, dn, "dn"))
	list := ber.NewSequence("attributes")
	for _, a := range attrs {
		list.AppendChild(a)
	}
	p.AppendChild(list)
	return p
}

// Attribute is a PartialAttribute of a SearchResultEntry.
func Attribute(name string, vals ...string) *ber.Packet {
	p := ber.NewSequence("attribute")
	p.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, name, "name"))
	set := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "values")
	for _, v := range vals {
		set.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, "value"))
	}
	p.AppendChild(set)
	return p
}

// Reference is a SearchResultReference to url.
func Reference(url string) *ber.Packet {
	p := ber.Encode(ber.ClassApplication, ber.TypeConstructed, goldap.ApplicationSearchResultReference, nil, "reference")
	p.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, url, "url"))
	return p
}

// Notice is the unsolicited notice of disconnection (RFC 4511 4.4.1).
func Notice() []byte {
	p := Result(goldap.ApplicationExtendedResponse, 52, "going away")
	p.AppendChild(ber.NewString(ber.ClassContext, ber.TypePrimitive, 10, "1.3.6.1.4.1.1466.20036", "responseName"))
	return Message(0, p)
}

func (s *Server) serve(c net.Conn) {
	r := bufio.NewReader(c)
	bound := ""
	for {
		c.SetDeadline(time.Now().Add(10 * time.Second))
		msg, err := ber.ReadPacket(r)
		if err != nil || len(msg.Children) < 2 {
			return
		}
		id, _ := msg.Children[0].Value.(int64)
		op := msg.Children[1]
		if op.ClassType != ber.ClassApplication {
			return
		}
		reply := func(p *ber.Packet) {
			m := message(id, p)
			s.mu.Lock()
			mangle := s.mangle
			s.mu.Unlock()
			if mangle != nil {
				c.Write(mangle(m))
				return
			}
			c.Write(m.Bytes())
		}
		switch op.Tag {
		case goldap.ApplicationUnbindRequest:
			return
		case goldap.ApplicationBindRequest:
			s.binds.Add(1)
			dn, code := s.bind(op)
			if code == 0 {
				bound = dn
			}
			reply(Result(goldap.ApplicationBindResponse, code, ""))
		case goldap.ApplicationSearchRequest:
			s.searches.Add(1)
			s.mu.Lock()
			notice, hook := s.notice, s.hook
			s.as = append(s.as, bound)
			s.mu.Unlock()
			if notice {
				c.Write(Notice())
				return
			}
			if hook != nil && len(op.Children) > 0 {
				if code := hook(op.Children[0].Data.String()); code >= 0 {
					reply(Result(goldap.ApplicationSearchResultDone, code, ""))
					continue
				}
			}
			entries, code := s.search(op)
			for _, e := range entries {
				reply(e)
			}
			reply(Result(goldap.ApplicationSearchResultDone, code, ""))
		case goldap.ApplicationExtendedRequest:
			if s.TLS == nil {
				reply(Result(goldap.ApplicationExtendedResponse, 2, "")) // protocolError
				continue
			}
			reply(Result(goldap.ApplicationExtendedResponse, 0, ""))
			tc := tls.Server(c, s.TLS)
			if tc.Handshake() != nil {
				return
			}
			c, r = tc, bufio.NewReader(tc)
		default:
			return
		}
	}
}

// bind returns who a simple bind is bound as and its result code.
func (s *Server) bind(op *ber.Packet) (string, int64) {
	if len(op.Children) != 3 || op.Children[2].ClassType != ber.ClassContext || op.Children[2].Tag != 0 {
		return "", 2
	}
	dn, pw := op.Children[1].Data.String(), op.Children[2].Data.String()
	if pw == "" {
		return "", 0 // unauthenticated bind: real servers accept it
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if strings.EqualFold(e.DN, dn) && e.Password != "" && e.Password == pw {
			return dn, 0
		}
	}
	return "", 49
}

func (s *Server) search(op *ber.Packet) ([]*ber.Packet, int64) {
	if len(op.Children) != 8 {
		return nil, 2
	}
	base := op.Children[0].Data.String()
	scope, _ := op.Children[1].Value.(int64)
	sizeLimit, _ := op.Children[3].Value.(int64)
	filter := op.Children[6]
	var want []string
	for _, a := range op.Children[7].Children {
		want = append(want, strings.ToLower(a.Data.String()))
	}
	described, err := goldap.DecompileFilter(filter)
	if err != nil {
		described = "?"
	}
	s.mu.Lock()
	s.filters = append(s.filters, described)
	entries := append([]Entry(nil), s.entries...)
	s.mu.Unlock()
	var out []*ber.Packet
	for _, e := range entries {
		if !underBase(e.DN, base) {
			continue
		}
		if scope == 1 && strings.Count(strings.TrimSuffix(strings.ToLower(e.DN), ","+strings.ToLower(base)), ",") > 0 {
			continue // below a direct child
		}
		ok, valid := match(filter, e)
		if !valid {
			return nil, 2
		}
		if !ok {
			continue
		}
		if sizeLimit > 0 && int64(len(out)) >= sizeLimit {
			return out, 4
		}
		out = append(out, encodeEntry(e, want))
	}
	return out, 0
}

func underBase(dn, base string) bool {
	dn, base = strings.ToLower(dn), strings.ToLower(base)
	return base == "" || dn == base || strings.HasSuffix(dn, ","+base)
}

func encodeEntry(e Entry, want []string) *ber.Packet {
	var attrs []*ber.Packet
	for name, vals := range e.Attrs {
		if len(want) > 0 && !contains(want, strings.ToLower(name)) {
			continue
		}
		attrs = append(attrs, Attribute(name, vals...))
	}
	return SearchEntry(e.DN, attrs...)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func attrValues(e Entry, name string) []string {
	for k, v := range e.Attrs {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return nil
}

// match evaluates a filter against e; valid is false for an unknown choice.
func match(f *ber.Packet, e Entry) (ok, valid bool) {
	if f.ClassType != ber.ClassContext {
		return false, false
	}
	switch f.Tag {
	case goldap.FilterAnd, goldap.FilterOr:
		and := f.Tag == goldap.FilterAnd
		for _, p := range f.Children {
			m, v := match(p, e)
			if !v {
				return false, false
			}
			if and && !m {
				return false, true
			}
			if !and && m {
				return true, true
			}
		}
		return and, true
	case goldap.FilterNot:
		if len(f.Children) != 1 {
			return false, false
		}
		m, v := match(f.Children[0], e)
		return !m, v
	case goldap.FilterEqualityMatch:
		if len(f.Children) != 2 {
			return false, false
		}
		a, v := f.Children[0].Data.String(), f.Children[1].Data.String()
		for _, x := range attrValues(e, a) {
			if strings.EqualFold(x, v) {
				return true, true
			}
		}
		return false, true
	case goldap.FilterPresent:
		a := f.Data.String()
		if strings.EqualFold(a, "objectClass") {
			return true, true
		}
		return len(attrValues(e, a)) > 0, true
	}
	return false, false
}
