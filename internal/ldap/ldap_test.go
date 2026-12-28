package ldap_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	goldap "github.com/go-ldap/ldap/v3"

	"commandcenter/internal/ldap"
	"commandcenter/internal/ldap/ldaptest"
	"commandcenter/internal/meta"
)

const (
	serviceDN = "cn=svc,dc=example,dc=org"
	servicePW = "svc-secret"
	aliceDN   = "uid=alice,ou=people,dc=example,dc=org"
)

func seed(s *ldaptest.Server) {
	s.Add(ldaptest.Entry{DN: serviceDN, Password: servicePW})
	s.Add(ldaptest.Entry{DN: aliceDN, Password: "alice-pw", Attrs: map[string][]string{
		"uid": {"alice"}, "cn": {"Alice Liddell"}, "mail": {"alice@example.org"}, "objectClass": {"person"},
		"memberOf": {"cn=cc-admins,ou=groups,dc=example,dc=org", "cn=devs,ou=groups,dc=example,dc=org"}}})
	s.Add(ldaptest.Entry{DN: "uid=bob,ou=people,dc=example,dc=org", Password: "bob-pw", Attrs: map[string][]string{
		"uid": {"bob"}, "cn": {"Bob"}, "objectClass": {"person"}}})
}

func config(url string) meta.LDAP {
	c := meta.DefaultLDAP()
	c.URL = url
	c.BindDN, c.BindPassword = serviceDN, servicePW
	c.UserBaseDN = "ou=people,dc=example,dc=org"
	c.TimeoutSeconds = 2
	return c
}

func TestEscapeFilter(t *testing.T) {
	got := ldap.EscapeFilter("a*b(c)d\\e\x00f")
	if want := `a\2ab\28c\29d\5ce\00f`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := ldap.UserFilter("(&(objectClass=person)(uid={user}))", "*)(uid=*"); got != `(&(objectClass=person)(uid=\2a\29\28uid=\2a))` {
		t.Fatalf("UserFilter = %q", got)
	}
	// Bytes over 0x7f are escaped too (go-ldap's EscapeFilter): a name that is
	// not UTF-8 still makes a filter, of its very bytes.
	if got, want := ldap.EscapeFilter("jü\xff"), `j\c3\bc\ff`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if err := ldap.CheckFilter(ldap.UserFilter("(uid={user})", "\xff")); err != nil {
		t.Fatalf("a name that is not UTF-8: %v", err)
	}
}

func TestCheckFilter(t *testing.T) {
	for _, ok := range []string{"(uid=x)", "(&(objectClass=person)(uid=x))", "(|(a=1)(b=2))", "(!(a=1))", "(cn=*)",
		`(uid=\2a\29)`, "(&(objectClass=person)(|(uid=a)(mail=a@b))(!(disabled=TRUE)))", "(uid=)", "(cn=Jürgen)",
		"(uid=a&b|c!)", strings.Repeat("(!", 16) + "(a=1)" + strings.Repeat(")", 16)} {
		if err := ldap.CheckFilter(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "uid=x", "(uid=x", "(uid=x))", "(uid=a*)", "(uid>=1)", "(&)", "(=x)",
		`(uid=\2)`, `(uid=\zz)`, "(uid=x)(uid=y)", "(uid=(x)", strings.Repeat("(!", 40) + "(a=1)" + strings.Repeat(")", 40),
		strings.Repeat("(!", 17) + "(a=1)" + strings.Repeat(")", 17),
		// What go-ldap compiles and this client does not send.
		"(uid<=1)", "(uid~=x)", "(uid:=x)", "(uid:dn:2.4.6.8.10:=x)", "(:dn:2.4.6.8.10:=x)", "(*=x)", "(uid=*a)",
		"((uid=x))", "(&((uid=x)))", "(uid=a&(b)", "(uid=a(b)", "(u id=x)", "( uid=x)", "(uid(=x)", "(c\\6e=x)", "(=*)",
		"(|)", "(!)", "(!(a=1)(b=2))", "(&(a=1) (b=2))",
		// Not UTF-8 (go-ldap refuses it; an escape says the same).
		"(cn=\xff)"} {
		if err := ldap.CheckFilter(bad); err == nil {
			t.Errorf("%q accepted", bad)
		} else if !strings.HasPrefix(err.Error(), "ldap filter: ") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	// The escaped injection compiles to one equality with the literal value.
	f := ldap.UserFilter("(uid={user})", "*)(uid=*")
	if err := ldap.CheckFilter(f); err != nil {
		t.Fatal(err)
	}
	p, err := goldap.CompileFilter(f)
	if err != nil || p.Tag != goldap.FilterEqualityMatch || p.Children[1].Data.String() != "*)(uid=*" {
		t.Fatalf("not one literal value: %v %v", p, err)
	}
}

func TestAuthenticate(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	cl := &ldap.Client{}
	ctx := context.Background()
	cfg := config(s.URL("ldap"))

	u, err := cl.Authenticate(ctx, cfg, "alice", "alice-pw")
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != "alice" || u.Name != "Alice Liddell" || u.Email != "alice@example.org" || u.DN != aliceDN || len(u.Groups) != 2 {
		t.Fatalf("user %+v", u)
	}
	if _, err := cl.Authenticate(ctx, cfg, "alice", "wrong"); !errors.Is(err, ldap.ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := cl.Authenticate(ctx, cfg, "nobody", "x"); !errors.Is(err, ldap.ErrNoSuchUser) {
		t.Fatalf("unknown: %v", err)
	}
	// Service bind failure.
	bad := cfg
	bad.BindPassword = "nope"
	if _, err := cl.Authenticate(ctx, bad, "alice", "alice-pw"); !errors.Is(err, ldap.ErrInvalidCredentials) {
		t.Fatalf("service bind: %v", err)
	}
}

func TestAuthenticateRefusesEmptyPassword(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	cl := &ldap.Client{}
	cfg := config(s.URL("ldap"))
	// The fake (like real servers) accepts an unauthenticated bind; the
	// client must never send one.
	before := s.Binds()
	if _, err := cl.Authenticate(context.Background(), cfg, "alice", ""); !errors.Is(err, ldap.ErrInvalidCredentials) {
		t.Fatalf("empty password: %v", err)
	}
	if _, err := cl.Authenticate(context.Background(), cfg, "", "x"); !errors.Is(err, ldap.ErrInvalidCredentials) {
		t.Fatalf("empty user: %v", err)
	}
	if s.Binds() != before {
		t.Fatalf("contacted the server: %d binds", s.Binds()-before)
	}
}

func TestFilterInjection(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	cl := &ldap.Client{}
	cfg := config(s.URL("ldap"))
	cfg.UserFilter = "(&(objectClass=person)(uid={user}))"
	for _, name := range []string{"*", "*)(uid=*", "alice)(|(uid=*", "al*"} {
		if _, err := cl.Authenticate(context.Background(), cfg, name, "alice-pw"); !errors.Is(err, ldap.ErrNoSuchUser) {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, f := range s.Filters() {
		if strings.Count(f, "(") != 3 { // (&(objectClass=person)(uid=…)) only
			t.Errorf("search widened: %s", f)
		}
	}
}

func TestSearchAmbiguous(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	s.Add(ldaptest.Entry{DN: "uid=alice,ou=other,ou=people,dc=example,dc=org", Password: "alice-pw",
		Attrs: map[string][]string{"uid": {"alice"}}})
	cl := &ldap.Client{}
	if _, err := cl.Authenticate(context.Background(), config(s.URL("ldap")), "alice", "alice-pw"); !errors.Is(err, ldap.ErrAmbiguous) {
		t.Fatalf("two entries: %v", err)
	}
}

func TestFind(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	cl := &ldap.Client{}
	cfg := config(s.URL("ldap"))
	u, err := cl.Find(context.Background(), cfg, "alice")
	if err != nil || u.ID != "alice" {
		t.Fatalf("%+v %v", u, err)
	}
	s.Remove(aliceDN)
	if _, err := cl.Find(context.Background(), cfg, "alice"); !errors.Is(err, ldap.ErrNoSuchUser) {
		t.Fatalf("removed: %v", err)
	}
	s.SetDown(true)
	_, err = cl.Find(context.Background(), cfg, "bob")
	if err == nil || errors.Is(err, ldap.ErrNoSuchUser) {
		t.Fatalf("outage must be an error distinct from no such user: %v", err)
	}
}

func selfSigned(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, pool
}

func TestStartTLSAndLDAPS(t *testing.T) {
	tc, pool := selfSigned(t)
	ctx := context.Background()

	s := ldaptest.New(t, nil)
	s.TLS = tc
	seed(s)
	cfg := config(s.URL("ldap"))
	cfg.StartTLS = true
	if _, err := ldap.NewTestClient(pool).Authenticate(ctx, cfg, "alice", "alice-pw"); err != nil {
		t.Fatalf("starttls: %v", err)
	}
	// Verification is on by default: an untrusted certificate fails.
	if _, err := (&ldap.Client{}).Authenticate(ctx, cfg, "alice", "alice-pw"); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("untrusted starttls: %v", err)
	}
	cfg.InsecureSkipVerify = true
	if _, err := (&ldap.Client{}).Authenticate(ctx, cfg, "alice", "alice-pw"); err != nil {
		t.Fatalf("insecure starttls: %v", err)
	}

	ss := ldaptest.New(t, tc)
	seed(ss)
	cfg = config(ss.URL("ldaps"))
	if _, err := ldap.NewTestClient(pool).Authenticate(ctx, cfg, "alice", "alice-pw"); err != nil {
		t.Fatalf("ldaps: %v", err)
	}
	if _, err := (&ldap.Client{}).Authenticate(ctx, cfg, "alice", "alice-pw"); err == nil {
		t.Fatal("untrusted ldaps accepted")
	}
}

// rawServer answers every connection with reply, then waits for the client.
func rawServer(t *testing.T, reply []byte) string {
	return rawServerHold(t, reply, true)
}

// rawServerHold is rawServer; without hold it closes the connection after the reply.
func rawServerHold(t *testing.T, reply []byte, hold bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				r := bufio.NewReader(c)
				ber.ReadPacket(r) // the request
				c.Write(reply)
				if hold {
					r.ReadByte()
				}
			}()
		}
	}()
	return "ldap://" + ln.Addr().String()
}

// A broken answer to the service bind fails the login, within the timeout
// (an answer for another message id is not one: the bind waits for its own).
func TestMalformedResponses(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	cfg := config(s.URL("ldap"))
	for name, mangle := range map[string]func(m *ber.Packet) []byte{
		"truncated": func(m *ber.Packet) []byte { b := m.Bytes(); return b[:len(b)-2] },
		"wrong id":  func(m *ber.Packet) []byte { return ldaptest.Message(7, m.Children[1]) },
		"bad result": func(m *ber.Packet) []byte {
			op := ber.Encode(ber.ClassApplication, ber.TypeConstructed, goldap.ApplicationBindResponse, nil, "")
			op.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "x", ""))
			return ldaptest.Message(1, op)
		},
		"not a message": func(*ber.Packet) []byte {
			return ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "x", "").Bytes()
		},
		// Ignored one by one, but not without end: past 2 MiB the bind fails.
		"a flood for another id": func(m *ber.Packet) []byte {
			return bytes.Repeat(ldaptest.Message(7, ldaptest.Result(goldap.ApplicationBindResponse, 0, strings.Repeat("x", 1000))), 3000)
		},
		"over the message cap": func(m *ber.Packet) []byte {
			return ldaptest.Message(1, ldaptest.Result(goldap.ApplicationBindResponse, 0, strings.Repeat("x", 1<<20)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s.SetMangle(mangle)
			defer s.SetMangle(nil)
			start := time.Now()
			_, err := (&ldap.Client{}).Authenticate(context.Background(), cfg, "alice", "alice-pw")
			if err == nil {
				t.Fatal("accepted")
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("not bounded: %v", took)
			}
			if strings.HasPrefix(name, "a flood") && !strings.Contains(err.Error(), "bytes") {
				t.Fatalf("flood: %v", err)
			}
		})
	}
}

func TestReadTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			time.Sleep(3 * time.Second) // never answers
			c.Close()
		}
	}()
	c, err := ldap.Dial(context.Background(), ldap.DialOptions{URL: "ldap://" + ln.Addr().String(), Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	if err := c.Bind("cn=x", "pw"); err == nil {
		t.Fatal("no timeout")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

// A context that ended between two operations stops the next one: setting
// that operation's deadline must not undo the one the context's end set.
func TestCancelBetweenOperations(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			time.Sleep(3 * time.Second) // never answers
			c.Close()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	c, err := ldap.Dial(ctx, ldap.DialOptions{URL: "ldap://" + ln.Addr().String(), Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cancel()
	time.Sleep(100 * time.Millisecond) // the end of ctx reaches the connection before the bind
	start := time.Now()
	if err := c.Bind("cn=x", "pw"); !errors.Is(err, context.Canceled) {
		t.Fatalf("bind after cancel: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("bind after cancel took %v", took)
	}
}

func TestMapRoles(t *testing.T) {
	cfg := meta.DefaultLDAP()
	cfg.GroupMappings = []meta.GroupMapping{
		{Group: "CC-Admins", Roles: []string{"admin"}},
		{Group: "cn=devs,ou=groups,dc=example,dc=org", Roles: []string{"deployer", "reader"}},
		{Group: "cn=devs,ou=other,dc=example,dc=org", Roles: []string{"other"}},
	}
	cfg.DefaultRoles = []string{"reader", "base"}
	roles, matched := ldap.MapRoles(cfg, []string{"cn=cc-admins,ou=groups,dc=example,dc=org", "CN=Devs,OU=Groups,DC=example,DC=org", "cn=nobody"})
	if strings.Join(roles, ",") != "admin,deployer,reader,base" || len(matched) != 2 {
		t.Fatalf("roles %v matched %v", roles, matched)
	}
	if roles, _ := ldap.MapRoles(cfg, nil); strings.Join(roles, ",") != "reader,base" {
		t.Fatalf("defaults only: %v", roles)
	}
	if ldap.GroupMatches("cn=x\\,y,ou=g", "x\\,y") != true || ldap.GroupMatches("ou=g", "") {
		t.Fatal("GroupMatches")
	}
}

func TestDiagnose(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	cfg := config(s.URL("ldap"))
	cfg.GroupMappings = []meta.GroupMapping{{Group: "cc-admins", Roles: []string{"admin"}}}
	steps := (&ldap.Client{}).Diagnose(context.Background(), cfg, "alice", "alice-pw")
	var names []string
	for _, st := range steps {
		names = append(names, st.Step)
		if !st.OK {
			t.Errorf("step %s failed: %s", st.Step, st.Detail)
		}
		if strings.Contains(st.Detail, servicePW) || strings.Contains(st.Detail, "alice-pw") {
			t.Errorf("secret in %s: %s", st.Step, st.Detail)
		}
	}
	if strings.Join(names, ",") != "connect,bind,search,userBind,groups" {
		t.Fatalf("steps %v", names)
	}
	if d := steps[len(steps)-1].Detail; !strings.Contains(d, "cc-admins") || !strings.Contains(d, "admin") {
		t.Fatalf("groups detail %q", d)
	}
	// A wrong password stops at userBind.
	steps = (&ldap.Client{}).Diagnose(context.Background(), cfg, "alice", "bad")
	if last := steps[len(steps)-1]; last.Step != "userBind" || last.OK {
		t.Fatalf("%+v", steps)
	}
	// Without a user only the connection and the service bind run.
	steps = (&ldap.Client{}).Diagnose(context.Background(), cfg, "", "")
	if len(steps) != 2 || !steps[1].OK {
		t.Fatalf("%+v", steps)
	}
	// A bad service password is reported, never echoed.
	cfg.BindPassword = "the-wrong-secret"
	steps = (&ldap.Client{}).Diagnose(context.Background(), cfg, "", "")
	if last := steps[len(steps)-1]; last.Step != "bind" || last.OK || strings.Contains(last.Detail, "the-wrong-secret") {
		t.Fatalf("%+v", steps)
	}
	// Unreachable server.
	s.SetDown(true)
	steps = (&ldap.Client{}).Diagnose(context.Background(), cfg, "", "")
	if len(steps) == 0 || steps[len(steps)-1].OK {
		t.Fatalf("%+v", steps)
	}
}

// msg1 builds an LDAPMessage with id 1 (the first request's) for a raw server.
func msg1(op *ber.Packet) []byte { return ldaptest.Message(1, op) }

func searchDone() []byte {
	return msg1(ldaptest.Result(goldap.ApplicationSearchResultDone, 0, ""))
}

func entryMsg(dn string, attrs ...*ber.Packet) []byte {
	return msg1(ldaptest.SearchEntry(dn, attrs...))
}

func attr(name string, vals ...string) *ber.Packet { return ldaptest.Attribute(name, vals...) }

func rawSearch(t *testing.T, reply []byte, attrs ...string) ([]ldap.Entry, error) {
	t.Helper()
	c, err := ldap.Dial(context.Background(), ldap.DialOptions{URL: rawServer(t, reply), Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.Search(ldap.SearchRequest{BaseDN: "dc=x", Filter: "(uid=a)", Attributes: attrs, SizeLimit: 2})
}

// allocated runs f and returns the bytes it allocated.
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

func TestOversizedMessageRejected(t *testing.T) {
	// One 2 MiB entry: over the 1 MiB message cap, refused before it is read.
	big := append(entryMsg("uid=a,dc=x", attr("uid", strings.Repeat("x", 2<<20))), searchDone()...)
	var err error
	n := allocated(func() { _, err = rawSearch(t, big, "uid") })
	if err == nil || !strings.Contains(err.Error(), "greater than maximum 1048576") {
		t.Fatalf("oversized message: %v", err)
	}
	t.Logf("allocated %d bytes", n)
	if n > 1<<20 && !raceEnabled {
		t.Fatalf("allocated %d bytes for a refused message", n)
	}
}

func TestHighCardinalityEntryRejected(t *testing.T) {
	// ~900 KiB of 2-byte values in one attribute (under the message cap).
	vals := make([]string, 450_000)
	reply := append(entryMsg("uid=a,dc=x", attr("memberOf", vals...)), searchDone()...)
	var err error
	n := allocated(func() { _, err = rawSearch(t, reply, "memberOf") })
	if err == nil {
		t.Fatal("450k values accepted")
	}
	t.Logf("allocated %d bytes", n)
	// go-ldap's decoder builds the whole message, a packet of some 170 bytes
	// per value, before the count refuses it: about 150 MiB for this one, at
	// most the message cap (1 MiB) over 2 bytes a value.
	if n > 256<<20 && !raceEnabled {
		t.Fatalf("allocated %d bytes", n)
	}
	// Too many attributes.
	var attrs []*ber.Packet
	for i := 0; i < 65; i++ {
		attrs = append(attrs, attr(fmt.Sprintf("a%d", i), "v"))
	}
	if _, err := rawSearch(t, append(entryMsg("uid=a,dc=x", attrs...), searchDone()...), "uid"); err == nil {
		t.Fatal("65 attributes accepted")
	}
	// Many values of an attribute nobody asked for are still bounded.
	vals = make([]string, 2000)
	if _, err := rawSearch(t, append(entryMsg("uid=a,dc=x", attr("junk", vals...)), searchDone()...), "uid"); err == nil {
		t.Fatal("2000 unrequested values accepted")
	}
}

func TestOnlyRequestedAttributesKept(t *testing.T) {
	reply := append(entryMsg("uid=a,dc=x", attr("uid", "a"), attr("jpegPhoto", strings.Repeat("p", 1000)), attr("CN", "A")), searchDone()...)
	es, err := rawSearch(t, reply, "uid", "cn")
	if err != nil || len(es) != 1 {
		t.Fatalf("%v %v", es, err)
	}
	if _, ok := es[0].Attrs["jpegphoto"]; ok || es[0].First("cn") != "A" || es[0].First("uid") != "a" {
		t.Fatalf("attrs %v", es[0].Attrs)
	}
}

func TestSearchReferenceIgnored(t *testing.T) {
	ref := msg1(ldaptest.Reference("ldap://elsewhere/dc=x"))
	reply := append(append(ref, entryMsg("uid=a,dc=x", attr("uid", "a"))...), searchDone()...)
	es, err := rawSearch(t, reply, "uid")
	if err != nil || len(es) != 1 || es[0].DN != "uid=a,dc=x" {
		t.Fatalf("%v %v", es, err)
	}
}

// A notice of disconnection (message id 0) answers nothing: with the close
// that follows it the search fails at once, and without one at the timeout.
func TestNoticeOfDisconnection(t *testing.T) {
	for _, hold := range []bool{false, true} {
		c, err := ldap.Dial(context.Background(), ldap.DialOptions{URL: rawServerHold(t, ldaptest.Notice(), hold), Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = c.Search(ldap.SearchRequest{BaseDN: "dc=x", Filter: "(uid=a)", Attributes: []string{"uid"}, SizeLimit: 2})
		c.Close()
		if took := time.Since(start); err == nil || took > 2*time.Second || !hold && took > 500*time.Millisecond {
			t.Errorf("hold %v: %v after %v", hold, err, took)
		}
	}
}

// Fix round 2: dial-phase failures are typed (*ldap.DialError); failures
// after the service bind are not.
func TestDialErrorPhases(t *testing.T) {
	ctx := context.Background()
	cl := &ldap.Client{}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := ln.Addr().String()
	ln.Close()
	cfg := config("ldap://" + closed)
	var de *ldap.DialError
	if _, err := cl.Authenticate(ctx, cfg, "alice", "pw"); !errors.As(err, &de) || de.Phase != "connect" {
		t.Fatalf("connect: %v", err)
	}
	s := ldaptest.New(t, nil)
	seed(s)
	cfg = config(s.URL("ldap"))
	cfg.StartTLS = true // the fake has no TLS: StartTLS fails
	if _, err := cl.Authenticate(ctx, cfg, "alice", "alice-pw"); !errors.As(err, &de) || de.Phase != "starttls" {
		t.Fatalf("starttls: %v", err)
	}
	cfg.StartTLS = false
	s.SetDown(true) // connect works, the service bind reads EOF
	if _, err := cl.Authenticate(ctx, cfg, "alice", "alice-pw"); !errors.As(err, &de) || de.Phase != "bind" {
		t.Fatalf("service bind I/O: %v", err)
	}
	s.SetDown(false)
	bad := cfg
	bad.BindPassword = "wrong"
	if _, err := cl.Authenticate(ctx, bad, "alice", "alice-pw"); errors.As(err, &de) || !errors.Is(err, ldap.ErrInvalidCredentials) {
		t.Fatalf("service bind refused is an answer, not a dial error: %v", err)
	}
	s.SetNoticeOnSearch(true)
	if _, err := cl.Authenticate(ctx, cfg, "alice", "alice-pw"); err == nil || errors.As(err, &de) {
		t.Fatalf("notice after the bind: %v", err)
	}
}

// UserOneLevel finds the direct children of the base only; the whole subtree
// is the default.
func TestUserOneLevel(t *testing.T) {
	s := ldaptest.New(t, nil)
	s.Add(ldaptest.Entry{DN: "uid=a,ou=people,dc=x", Password: "pw", Attrs: map[string][]string{"uid": {"a"}}})
	s.Add(ldaptest.Entry{DN: "uid=b,ou=sub,ou=people,dc=x", Password: "pw", Attrs: map[string][]string{"uid": {"b"}}})
	cfg := meta.DefaultLDAP()
	cfg.URL, cfg.UserBaseDN = s.URL("ldap"), "ou=people,dc=x"
	cl := &ldap.Client{}
	for _, c := range []struct {
		oneLevel bool
		user     string
		err      error
	}{{false, "a", nil}, {false, "b", nil}, {true, "a", nil}, {true, "b", ldap.ErrNoSuchUser}} {
		cfg.UserOneLevel = c.oneLevel
		if _, err := cl.Authenticate(context.Background(), cfg, c.user, "pw"); !errors.Is(err, c.err) {
			t.Errorf("one level %v, user %s: %v, want %v", c.oneLevel, c.user, err, c.err)
		}
	}
}

// GroupsAsRoles grants the role named as a group, by a DN's first value or a
// plain name, beside the mappings; never the admin role.
func TestMapRolesGroupsAsRoles(t *testing.T) {
	cfg := meta.LDAP{GroupMappings: []meta.GroupMapping{{Group: "mapped", Roles: []string{"from-mapping"}}}, DefaultRoles: []string{"everyone"}}
	groups := []string{"cn=devs,ou=groups,dc=x", "ops", "cn=mapped,ou=groups,dc=x", "cn=admin,ou=groups,dc=x", "admin", " "}
	if roles, _ := ldap.MapRoles(cfg, groups); !slices.Equal(roles, []string{"from-mapping", "everyone"}) {
		t.Errorf("without GroupsAsRoles: %v", roles)
	}
	cfg.GroupsAsRoles = true
	if roles, _ := ldap.MapRoles(cfg, groups); !slices.Equal(roles, []string{"from-mapping", "everyone", "devs", "ops", "mapped"}) {
		t.Errorf("with GroupsAsRoles: %v", roles)
	}
}

// staticConfig reads groups from the group entries under ou=groups.
func staticConfig(url, class, memberAttr, format string) meta.LDAP {
	c := config(url)
	c.GroupType, c.GroupBaseDN, c.GroupObjectClass, c.GroupIDAttr = meta.LDAPGroupsStatic, "ou=groups,dc=example,dc=org", class, "cn"
	c.GroupMemberAttr, c.GroupMemberFormat = memberAttr, format
	return c
}

func group(dn, class, attr string, members ...string) ldaptest.Entry {
	return ldaptest.Entry{DN: dn, Attrs: map[string][]string{"objectClass": {class}, "cn": {firstRDN(dn)}, attr: members}}
}

func firstRDN(dn string) string {
	v, _, _ := strings.Cut(strings.TrimPrefix(dn, "cn="), ",")
	return v
}

// The three shapes of a member, one level and the whole subtree: the groups
// are what the group entries say, not what the user's attribute says (seed
// gives alice memberOf cc-admins and devs). They are read as the service
// account, after the bind, and the re-check reads them as well.
func TestStaticGroups(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	const direct, nested = "cn=team,ou=groups,dc=example,dc=org", "cn=deep,ou=sub,ou=groups,dc=example,dc=org"
	s.Add(group(direct, "groupOfNames", "member", aliceDN))
	s.Add(group(nested, "groupOfNames", "member", aliceDN))
	s.Add(group("cn=others,ou=groups,dc=example,dc=org", "groupOfNames", "member", "uid=bob,ou=people,dc=example,dc=org"))
	s.Add(group("cn=outside,ou=elsewhere,dc=example,dc=org", "groupOfNames", "member", aliceDN))
	s.Add(group("cn=wrong-class,ou=groups,dc=example,dc=org", "organizationalRole", "member", aliceDN))
	s.Add(group("cn=posix,ou=groups,dc=example,dc=org", "posixGroup", "memberUid", "alice"))
	s.Add(group("cn=uniq,ou=groups,dc=example,dc=org", "groupOfUniqueNames", "uniqueMember", aliceDN))
	url := s.URL("ldap")
	cl := &ldap.Client{}
	ctx := context.Background()
	for name, c := range map[string]struct {
		cfg     meta.LDAP
		subtree bool
		want    []string
	}{
		"member by DN":      {cfg: staticConfig(url, "groupOfNames", "member", "${dn}"), want: []string{"team", direct}},
		"subtree":           {cfg: staticConfig(url, "groupOfNames", "member", "${dn}"), subtree: true, want: []string{"team", direct, "deep", nested}},
		"memberUid by name": {cfg: staticConfig(url, "posixGroup", "memberUid", "${username}"), want: []string{"posix", "cn=posix,ou=groups,dc=example,dc=org"}},
		"a DN made of the name": {cfg: staticConfig(url, "groupOfUniqueNames", "uniqueMember", "uid=${username},ou=people,dc=example,dc=org"),
			want: []string{"uniq", "cn=uniq,ou=groups,dc=example,dc=org"}},
	} {
		t.Run(name, func(t *testing.T) {
			c.cfg.GroupSubtree = c.subtree
			u, err := cl.Authenticate(ctx, c.cfg, "alice", "alice-pw")
			if err != nil || u.GroupsErr != nil || !slices.Equal(u.Groups, c.want) {
				t.Fatalf("authenticate: %v %v %v, want %v", u.Groups, u.GroupsErr, err, c.want)
			}
			if u, err = cl.Find(ctx, c.cfg, "alice"); err != nil || u.GroupsErr != nil || !slices.Equal(u.Groups, c.want) {
				t.Fatalf("find: %v %v %v, want %v", u.Groups, u.GroupsErr, err, c.want)
			}
		})
	}
	for _, as := range s.SearchedAs() {
		if as != serviceDN {
			t.Errorf("a search ran as %q", as)
		}
	}

	// The id attribute names a group, also when it is not the DN's first value.
	s.Add(ldaptest.Entry{DN: "cn=Platform Team,ou=groups,dc=example,dc=org", Attrs: map[string][]string{"objectClass": {"group"},
		"cn": {"Platform Team"}, "sAMAccountName": {"platform", "plat"}, "member": {aliceDN}}})
	byName := staticConfig(url, "group", "member", "${dn}")
	byName.GroupIDAttr = "sAMAccountName"
	if u, err := cl.Authenticate(ctx, byName, "alice", "alice-pw"); err != nil || !slices.Equal(u.Groups, []string{"platform", "plat", "cn=Platform Team,ou=groups,dc=example,dc=org"}) {
		t.Errorf("another id attribute: %+v %v", u, err)
	}

	// Without a service account, anonymously: the bind as alice does not stay.
	anon := staticConfig(url, "posixGroup", "memberUid", "${username}")
	anon.BindDN, anon.BindPassword = "", ""
	u, err := cl.Authenticate(ctx, anon, "alice", "alice-pw")
	if err != nil || u.GroupsErr != nil || len(u.Groups) != 2 {
		t.Fatalf("anonymous: %+v %v", u, err)
	}
	if as := s.SearchedAs(); as[len(as)-1] != "" {
		t.Errorf("the group search ran as %q", as[len(as)-1])
	}

	// A wrong password searches for no group.
	cfg := staticConfig(url, "groupOfNames", "member", "${dn}")
	before := s.Searches()
	if _, err := cl.Authenticate(ctx, cfg, "alice", "wrong"); !errors.Is(err, ldap.ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if got := s.Searches() - before; got != 1 {
		t.Errorf("%d searches for a wrong password", got)
	}
}

// LDAP injection here hands out roles: the value is escaped as a whole (RFC
// 4515 3), once, whatever the name or the DN holds.
func TestGroupFilterEscapes(t *testing.T) {
	cfg := meta.LDAP{GroupObjectClass: "posixGroup", GroupIDAttr: "cn", GroupMemberAttr: "memberUid", GroupMemberFormat: "${username}"}
	for name, want := range map[string]string{
		"alice":        `alice`,
		"*":            `\2a`,
		"(":            `\28`,
		")":            `\29`,
		`\`:            `\5c`,
		"a\x00b":       `a\00b`,
		"*)(cn=*":      `\2a\29\28cn=\2a`,
		"x)(|(cn=*))(": `x\29\28|\28cn=\2a\29\29\28`,
		`\2a`:          `\5c2a`,
		"${dn}":        "${dn}", // one pass: a name is not a format
	} {
		got := ldap.GroupFilter(cfg, name, "uid=the-dn")
		if w := "(&(objectClass=posixGroup)(cn=*)(memberUid=" + want + "))"; got != w {
			t.Errorf("%q: %s, want %s", name, got, w)
		}
		if err := ldap.CheckFilter(got); err != nil {
			t.Errorf("%q: %v", name, err)
		}
		p, err := goldap.CompileFilter(got)
		if err != nil || len(p.Children) != 3 || p.Children[2].Children[1].Data.String() != name {
			t.Errorf("%q does not stay one literal value: %v %v", name, p, err)
		}
	}
	// The format's own text and a DN are one value with the name; the class
	// cannot break out either.
	cfg.GroupMemberAttr, cfg.GroupMemberFormat = "member", `uid=${username},ou=a\,b,dc=x`
	if got, want := ldap.GroupFilter(cfg, "*", ""), `(&(objectClass=posixGroup)(cn=*)(member=uid=\2a,ou=a\5c,b,dc=x))`; got != want {
		t.Errorf("format: %s, want %s", got, want)
	}
	cfg.GroupMemberFormat = "${dn}"
	if got, want := ldap.GroupFilter(cfg, "x", `uid=a (b)\, c*,dc=x`), `(&(objectClass=posixGroup)(cn=*)(member=uid=a \28b\29\5c, c\2a,dc=x))`; got != want {
		t.Errorf("dn: %s, want %s", got, want)
	}
	cfg.GroupObjectClass = "x)(cn=*"
	if got, want := ldap.GroupFilter(cfg, "x", "y"), `(&(objectClass=x\29\28cn=\2a)(cn=*)(member=y))`; got != want {
		t.Errorf("class: %s, want %s", got, want)
	}

	// Against a directory: users whose id and DN hold what would widen the
	// search find none of the groups, and the DN of a real such user finds its own.
	s := ldaptest.New(t, nil)
	seed(s)
	s.Add(group("cn=posix,ou=groups,dc=example,dc=org", "posixGroup", "memberUid", "alice"))
	const odd = `uid=o\, (dd)*,ou=people,dc=example,dc=org`
	s.Add(group("cn=odd,ou=groups,dc=example,dc=org", "groupOfNames", "member", odd))
	s.Add(group("cn=plain,ou=groups,dc=example,dc=org", "groupOfNames", "member", aliceDN))
	s.Add(ldaptest.Entry{DN: odd, Password: "pw", Attrs: map[string][]string{"uid": {"odd"}}})
	byName := staticConfig(s.URL("ldap"), "posixGroup", "memberUid", "${username}")
	byName.UserFilter = "(cn={user})" // the search for the user must not stop it: its id is what goes in
	for _, id := range []string{"*", "*)(cn=*", ")(|(cn=*", `\2a`} {
		s.Add(ldaptest.Entry{DN: "uid=mallory,ou=people,dc=example,dc=org", Password: "pw",
			Attrs: map[string][]string{"uid": {id}, "cn": {"mallory"}}})
		u, err := (&ldap.Client{}).Authenticate(context.Background(), byName, "mallory", "pw")
		if err != nil || u.ID != id || len(u.Groups) != 0 || u.GroupsErr != nil {
			t.Errorf("id %q: %+v %v", id, u, err)
		}
		filters := s.Filters()
		if got, want := filters[len(filters)-1], ldap.GroupFilter(byName, id, ""); got != want {
			t.Errorf("id %q: the server got %s, want %s", id, got, want)
		}
	}
	byDN := staticConfig(s.URL("ldap"), "groupOfNames", "member", "${dn}")
	u, err := (&ldap.Client{}).Authenticate(context.Background(), byDN, "odd", "pw")
	if err != nil || u.GroupsErr != nil || !slices.Equal(u.Groups, []string{"odd", "cn=odd,ou=groups,dc=example,dc=org"}) {
		t.Errorf("a DN with what a filter escapes: %+v %v", u, err)
	}
}

// A failed search for groups fails nothing else and grants nothing: the user
// is who the password said, without groups, and the error says why. The next
// search starts over. Only a caller that left is an error.
func TestStaticGroupSearchFails(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	s.Add(group("cn=team,ou=groups,dc=example,dc=org", "groupOfNames", "member", aliceDN))
	cfg := staticConfig(s.URL("ldap"), "groupOfNames", "member", "${dn}")
	cfg.TimeoutSeconds = 1
	cl := &ldap.Client{}
	ctx := context.Background()
	check := func(t *testing.T, want string) {
		t.Helper()
		for what, read := range map[string]func() (ldap.User, error){
			"authenticate": func() (ldap.User, error) { return cl.Authenticate(ctx, cfg, "alice", "alice-pw") },
			"find":         func() (ldap.User, error) { return cl.Find(ctx, cfg, "alice") },
		} {
			u, err := read()
			if err != nil || u.ID != "alice" || len(u.Groups) != 0 || u.GroupsErr == nil || !strings.Contains(u.GroupsErr.Error(), want) {
				t.Errorf("%s: %+v, %v", what, u, err)
			}
		}
	}
	onGroups := func(answer func() int64) {
		s.SetSearchHook(func(base string) int64 {
			if base == cfg.GroupBaseDN {
				return answer()
			}
			return -1
		})
	}

	t.Run("no such base", func(t *testing.T) {
		onGroups(func() int64 { return 32 })
		check(t, "result code 32")
		steps := cl.Diagnose(ctx, cfg, "alice", "alice-pw")
		last := steps[len(steps)-1]
		if last.Step != "groups" || last.OK || !strings.Contains(last.Detail, "result code 32") || !strings.Contains(last.Detail, "without roles from groups") {
			t.Errorf("diagnostic: %+v", steps)
		}
		// A wrong password is still that.
		if _, err := cl.Authenticate(ctx, cfg, "alice", "wrong"); !errors.Is(err, ldap.ErrInvalidCredentials) {
			t.Errorf("wrong password: %v", err)
		}
	})
	t.Run("a slow server", func(t *testing.T) {
		answer := make(chan struct{})
		defer close(answer)
		onGroups(func() int64 { <-answer; return -1 })
		start := time.Now()
		u, err := cl.Authenticate(ctx, cfg, "alice", "alice-pw")
		if err != nil || u.GroupsErr == nil || len(u.Groups) != 0 {
			t.Errorf("%+v, %v", u, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("took %v with a timeout of 1s", took)
		}
	})
	t.Run("the caller leaves", func(t *testing.T) {
		left, cancel := context.WithCancel(ctx)
		defer cancel()
		onGroups(func() int64 { cancel(); time.Sleep(200 * time.Millisecond); return -1 })
		if _, err := cl.Find(left, cfg, "alice"); !errors.Is(err, context.Canceled) {
			t.Errorf("find: %v", err)
		}
	})
	s.SetSearchHook(nil)
	u, err := cl.Authenticate(ctx, cfg, "alice", "alice-pw")
	if err != nil || u.GroupsErr != nil || len(u.Groups) != 2 {
		t.Errorf("after the failures: %+v %v", u, err)
	}
}

// One user in many groups: up to the limit they arrive, beyond it the search
// has failed, whole: a few groups that happen to come first are not a state a
// role should hang on. A server that ignores the limit is stopped at it, and
// by the bytes it sends.
func TestGroupSearchBounded(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	for i := range 1024 {
		s.Add(group(fmt.Sprintf("cn=g%d,ou=groups,dc=example,dc=org", i), "groupOfNames", "member", aliceDN))
	}
	cfg := staticConfig(s.URL("ldap"), "groupOfNames", "member", "${dn}")
	cl := &ldap.Client{}
	u, err := cl.Authenticate(context.Background(), cfg, "alice", "alice-pw")
	if err != nil || u.GroupsErr != nil || len(u.Groups) != 2048 {
		t.Fatalf("at the limit: %d groups, %v %v", len(u.Groups), u.GroupsErr, err)
	}
	s.Add(group("cn=one-more,ou=groups,dc=example,dc=org", "groupOfNames", "member", aliceDN))
	u, err = cl.Authenticate(context.Background(), cfg, "alice", "alice-pw")
	if err != nil || len(u.Groups) != 0 || u.GroupsErr == nil || !strings.Contains(u.GroupsErr.Error(), "result code 4") {
		t.Fatalf("over the limit: %d groups, %v %v", len(u.Groups), u.GroupsErr, err)
	}

	search := func(reply []byte, limit int) ([]ldap.Entry, error) {
		c, err := ldap.Dial(context.Background(), ldap.DialOptions{URL: rawServer(t, reply), Timeout: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.Search(ldap.SearchRequest{BaseDN: "dc=x", Filter: "(cn=*)", Attributes: []string{"cn"}, SizeLimit: limit})
	}
	// More entries than asked for.
	var flood []byte
	for i := range 100 {
		flood = append(flood, entryMsg(fmt.Sprintf("cn=g%d,dc=x", i), attr("cn", "g"))...)
	}
	if es, err := search(append(flood, searchDone()...), 10); len(es) != 11 || err == nil {
		t.Errorf("past the size limit: %d entries, %v", len(es), err)
	}
	// References do not go on for ever.
	ref := msg1(ldaptest.Reference("ldap://elsewhere/dc=x"))
	if _, err := search(bytes.Repeat(ref, 100), 10); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Errorf("references: %v", err)
	}
	// Few entries, each just under the message cap, kept whole: stopped at
	// the bytes the search may read (4 MiB). go-ldap's decoder copies a value
	// at each level of the message: about 13 times what it reads.
	big := append(bytes.Repeat(entryMsg("cn=big,dc=x", attr("cn", strings.Repeat("x", 900<<10))), 60), searchDone()...)
	n := allocated(func() {
		if _, err = search(big, 1000); err == nil || !strings.Contains(err.Error(), "bytes") {
			t.Errorf("many big entries: %v", err)
		}
	})
	t.Logf("allocated %d bytes", n)
	if n > 80<<20 && !raceEnabled { // about 54 MiB
		t.Errorf("allocated %d bytes of the %d offered", n, len(big))
	}
}

// Of a static group the id attribute names the role, also when it is not the
// DN's first value; the DN is for the mappings; nothing makes an admin but a mapping.
func TestMapRolesStaticGroups(t *testing.T) {
	cfg := meta.LDAP{GroupType: meta.LDAPGroupsStatic, GroupsAsRoles: true, GroupMappings: []meta.GroupMapping{
		{Group: "cn=boss,ou=groups,dc=x", Roles: []string{"admin"}}, {Group: "named", Roles: []string{"from-name"}}}}
	groups := []string{"devs", "cn=devs,ou=groups,dc=x", "Platform", "cn=other-name,ou=groups,dc=x", "admin", "cn=admin,ou=groups,dc=x",
		"named", "cn=named,ou=groups,dc=x"}
	if roles, _ := ldap.MapRoles(cfg, groups); !slices.Equal(roles, []string{"from-name", "devs", "Platform", "named"}) {
		t.Errorf("roles: %v", roles)
	}
	roles, matched := ldap.MapRoles(cfg, append(groups, "boss", "cn=boss,ou=groups,dc=x"))
	if !slices.Contains(roles, "admin") || !slices.Contains(matched, "cn=boss,ou=groups,dc=x") {
		t.Errorf("mapped by DN: %v, %v", roles, matched)
	}
	// Dynamic groups read as before: the DN's first value.
	cfg.GroupType = meta.LDAPGroupsDynamic
	if roles, _ := ldap.MapRoles(cfg, []string{"cn=devs,ou=groups,dc=x"}); !slices.Equal(roles, []string{"devs"}) {
		t.Errorf("dynamic: %v", roles)
	}
}

func TestDiagnoseStaticGroups(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	s.Add(group("cn=team,ou=groups,dc=example,dc=org", "groupOfNames", "member", aliceDN))
	cfg := staticConfig(s.URL("ldap"), "groupOfNames", "member", "${dn}")
	cfg.GroupMappings = []meta.GroupMapping{{Group: "team", Roles: []string{"deployer"}}}
	for _, pw := range []string{"alice-pw", ""} { // the search for the user alone reads them too
		steps := (&ldap.Client{}).Diagnose(context.Background(), cfg, "alice", pw)
		last := steps[len(steps)-1]
		if last.Step != "groups" || !last.OK || !strings.Contains(last.Detail, "found under ou=groups,dc=example,dc=org: [team, cn=team,") ||
			!strings.Contains(last.Detail, "roles: [deployer]") {
			t.Errorf("%+v", steps)
		}
	}
}

// Several entries of many small values in one search, each under the message
// cap: go-ldap decodes some of them at once (it reads ahead of what it hands
// out), each costing far more memory than its bytes. The search is refused at
// the first entry over 1024 values of one attribute, and what it costs is
// bounded by the 4 MiB the search may read: the worst case of one connection.
func TestSeveralLargeEntriesInOneSearch(t *testing.T) {
	vals := make([]string, 450_000) // ~900 KiB of empty values
	one := entryMsg("cn=g,dc=x", attr("cn", vals...))
	reply := append(bytes.Repeat(one, 5), searchDone()...)
	var err error
	n := allocated(func() {
		c, derr := ldap.Dial(context.Background(), ldap.DialOptions{URL: rawServer(t, reply), Timeout: 5 * time.Second})
		if derr != nil {
			t.Fatal(derr)
		}
		defer c.Close()
		_, err = c.Search(ldap.SearchRequest{BaseDN: "dc=x", Filter: "(cn=*)", Attributes: []string{"cn"}, SizeLimit: 1000})
	})
	if err == nil || !strings.Contains(err.Error(), "more than 1024 values") && !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("five entries of 450k values: %v", err)
	}
	t.Logf("allocated %d bytes for %d offered: %v", n, len(reply), err)
	if n > 512<<20 && !raceEnabled { // about 180 MB
		t.Fatalf("allocated %d bytes", n)
	}
	// Entries within every per-entry bound (64 attributes of 1000 values)
	// stop at the bytes of the search.
	var attrs []*ber.Packet
	for i := range 64 {
		attrs = append(attrs, attr(fmt.Sprintf("a%d", i), slices.Repeat([]string{"fourteen-bytes"}, 1000)...))
	}
	reply = append(bytes.Repeat(entryMsg("cn=g,dc=x", attrs...), 6), searchDone()...)
	n = allocated(func() { _, err = rawSearchLimit(t, reply, 1000, "a0") })
	if err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("six entries of 64000 values: %v", err)
	}
	t.Logf("allocated %d bytes for %d offered", n, len(reply))
	if n > 512<<20 && !raceEnabled { // about 290 MB: 4 MiB read, some 70 times that
		t.Fatalf("allocated %d bytes", n)
	}
}

func rawSearchLimit(t *testing.T, reply []byte, limit int, attrs ...string) ([]ldap.Entry, error) {
	t.Helper()
	c, err := ldap.Dial(context.Background(), ldap.DialOptions{URL: rawServer(t, reply), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.Search(ldap.SearchRequest{BaseDN: "dc=x", Filter: "(uid=a)", Attributes: attrs, SizeLimit: limit})
}

// At most four LDAP connections are open at once in the process: a fifth
// waits for one of them to close, and a caller that leaves while it waits
// gets its context's error at once, without contacting the directory.
func TestConnectionsBounded(t *testing.T) {
	s := ldaptest.New(t, nil)
	seed(s)
	cfg := config(s.URL("ldap"))
	cfg.TimeoutSeconds = 10
	entered, gate := make(chan struct{}, 8), make(chan struct{})
	s.SetSearchHook(func(string) int64 { entered <- struct{}{}; <-gate; return -1 })
	open := sync.OnceFunc(func() { close(gate) })
	defer open() // also when the test fails: the server waits for its connections
	cl := &ldap.Client{}
	done := make(chan error, 8)
	find := func() { _, err := cl.Find(context.Background(), cfg, "alice"); done <- err }
	for range 4 {
		go find()
	}
	for range 4 {
		<-entered
	}
	go find() // the fifth
	time.Sleep(200 * time.Millisecond)
	if d := s.Dials(); d != 4 {
		t.Fatalf("%d connections while four are open", d)
	}
	left, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cl.Authenticate(left, cfg, "alice", "alice-pw"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting past the deadline: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("waited %v past a 100ms deadline", took)
	}
	if steps := cl.Diagnose(left, cfg, "", ""); len(steps) == 0 || steps[len(steps)-1].OK {
		t.Errorf("diagnose past the deadline: %+v", steps)
	}
	if d := s.Dials(); d != 4 {
		t.Fatalf("%d connections while four are open", d)
	}
	gate <- struct{}{} // one of the four finishes: the fifth goes on
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	<-entered
	if d := s.Dials(); d != 5 {
		t.Fatalf("%d connections after one closed", d)
	}
	open()
	for range 4 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}
