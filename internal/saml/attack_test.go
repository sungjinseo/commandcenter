package saml_test

import (
	"strings"
	"testing"
	"time"

	"commandcenter/internal/saml"
	"commandcenter/internal/saml/samltest"
)

// Attacks on the signature and encryption checks, and the outcomes that
// were pinned before the XML code moved to gosaml2/goxmldsig. A row marked
// stricter was accepted before the move and is refused by the libraries
// now (CHANGELOG, Removed).

// flagSets are the signature checks an SP can turn on.
var flagSets = []struct {
	name       string
	resp, asrt bool
}{{"response only", true, false}, {"assertion only", false, true}, {"both", true, true}}

func withFlags(sp *saml.SP, resp, asrt bool) *saml.SP {
	c := *sp
	c.ValidateResponseSignature, c.ValidateAssertionSignature = resp, asrt
	return &c
}

func refused(t *testing.T, sp *saml.SP, name, doc, req string) error {
	t.Helper()
	a, err := sp.ParseResponse(samltest.Encode(doc), req, now)
	if err == nil {
		t.Fatalf("%s: accepted (NameID %q)", name, a.NameID)
	}
	return err
}

func TestRejectsSignatureWrapping(t *testing.T) {
	idp := samltest.New(t)
	base := newSP(t, idp)
	p := idp.Defaults(entityID, acs, reqID, now)
	signedA := idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{})
	evilP := p
	evilP.AssertionID, evilP.NameID = "_evil", "admin"
	evil := samltest.Assertion(evilP)
	for _, f := range flagSets {
		sp := withFlags(base, f.resp, f.asrt)
		// The signed assertion as it was, an unsigned one in front of it.
		refused(t, sp, f.name+": unsigned assertion first", samltest.Response(p, evil+signedA), reqID)
		// The same behind it.
		refused(t, sp, f.name+": unsigned assertion last", samltest.Response(p, signedA+evil), reqID)
		// And under a signed response, which the insertion breaks.
		doc := idp.Sign(t, samltest.Response(p, signedA), p.ResponseID, samltest.SignOpts{})
		doc = strings.Replace(doc, "<saml:Assertion ", evil+"<saml:Assertion ", 1)
		refused(t, sp, f.name+": unsigned assertion in a signed response", doc, reqID)
	}
}

func TestRejectsSignatureOverOtherElement(t *testing.T) {
	idp := samltest.New(t)
	base := newSP(t, idp)
	p := idp.Defaults(entityID, acs, reqID, now)
	signedR := idp.Sign(t, samltest.Response(p, samltest.Assertion(p)), p.ResponseID, samltest.SignOpts{})
	sigStart, sigEnd := strings.Index(signedR, "<ds:Signature"), strings.Index(signedR, "</ds:Signature>")+len("</ds:Signature>")
	respSig, unsignedR := signedR[sigStart:sigEnd], signedR[:sigStart]+signedR[sigEnd:]
	signedA := idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{})
	aStart, aEnd := strings.Index(signedA, "<ds:Signature"), strings.Index(signedA, "</ds:Signature>")+len("</ds:Signature>")
	asrtSig, unsignedA := signedA[aStart:aEnd], signedA[:aStart]+signedA[aEnd:]
	afterIssuer := func(doc, id, sig string) string {
		at := strings.Index(doc, `ID="`+id+`"`)
		end := at + strings.Index(doc[at:], "</saml:Issuer>") + len("</saml:Issuer>")
		return doc[:end] + sig + doc[end:]
	}
	for _, f := range flagSets {
		sp := withFlags(base, f.resp, f.asrt)
		// The response's signature (Reference #response) moved into the assertion.
		refused(t, sp, f.name+": response signature in the assertion", afterIssuer(unsignedR, p.AssertionID, respSig), reqID)
		// The assertion's signature (Reference #assertion) moved onto the response.
		refused(t, sp, f.name+": assertion signature on the response", afterIssuer(samltest.Response(p, unsignedA), p.ResponseID, asrtSig), reqID)
		// The assertion's signature on an evil assertion that took over its ID
		// is the same thing as tampering; one with another ID references
		// another element.
		evilP := p
		evilP.AssertionID, evilP.NameID = "_evil", "admin"
		refused(t, sp, f.name+": assertion signature on another assertion", samltest.Response(p, afterIssuer(samltest.Assertion(evilP), "_evil", asrtSig)), reqID)
	}
}

func TestRejectsUnsignedAssertion(t *testing.T) {
	idp := samltest.New(t)
	base := newSP(t, idp)
	p := idp.Defaults(entityID, acs, reqID, now)
	for _, f := range flagSets {
		refused(t, withFlags(base, f.resp, f.asrt), f.name, samltest.Response(p, samltest.Assertion(p)), reqID)
	}
	// Checking nothing is refused outright.
	refused(t, withFlags(base, false, false), "nothing checked", build(t, idp, p, true, true), reqID)
}

func TestRejectsCommentInjection(t *testing.T) {
	idp := samltest.New(t)
	base := newSP(t, idp)
	for _, signA := range []bool{true, false} {
		p := idp.Defaults(entityID, acs, reqID, now)
		p.NameID = "admin@evil"
		// The comment goes in after signing: exclusive canonicalization
		// without comments leaves the digest as it was.
		doc := strings.Replace(build(t, idp, p, signA, !signA), ">admin@evil<", ">admin<!---->@evil<", 1)
		if !strings.Contains(doc, "admin<!---->@evil") {
			t.Fatal("bad fixture")
		}
		a, err := base.ParseResponse(samltest.Encode(doc), reqID, now)
		if err != nil {
			continue // refusing is also safe
		}
		if a.NameID != "admin@evil" {
			t.Fatalf("signA=%v: NameID %q, want admin@evil", signA, a.NameID)
		}
	}
}

func TestRejectsSHA1WhenOff(t *testing.T) {
	idp := samltest.New(t)
	sp := newSP(t, idp)
	p := idp.Defaults(entityID, acs, reqID, now)
	for _, c := range []struct {
		name string
		doc  string
	}{
		{"assertion", samltest.Response(p, idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{SHA1: true}))},
		{"response", idp.Sign(t, samltest.Response(p, samltest.Assertion(p)), p.ResponseID, samltest.SignOpts{SHA1: true})},
	} {
		sp.AllowSHA1 = false
		if err := refused(t, sp, c.name, c.doc, reqID); !strings.Contains(err.Error(), "SHA1") {
			t.Fatalf("%s: %v", c.name, err)
		}
		sp.AllowSHA1 = true
		mustOK(t, sp, c.doc, reqID)
	}
}

// TestSignaturePlacementMatrix pins, for each place a signature is and
// each set of checks, whether a Response is accepted.
func TestSignaturePlacementMatrix(t *testing.T) {
	idp := samltest.New(t)
	base := newSP(t, idp)
	type key struct{ placed, flags string }
	want := map[key]bool{
		{"response", "response only"}: true, {"response", "assertion only"}: false, {"response", "both"}: true,
		{"assertion", "response only"}: false, {"assertion", "assertion only"}: true, {"assertion", "both"}: true,
		{"both", "response only"}: true, {"both", "assertion only"}: true, {"both", "both"}: true,
	}
	for _, pl := range []struct {
		name         string
		signA, signR bool
	}{{"response", false, true}, {"assertion", true, false}, {"both", true, true}} {
		for _, f := range flagSets {
			p := idp.Defaults(entityID, acs, reqID, now)
			doc := build(t, idp, p, pl.signA, pl.signR)
			sp := withFlags(base, f.resp, f.asrt)
			_, err := sp.ParseResponse(samltest.Encode(doc), reqID, now)
			if got := err == nil; got != want[key{pl.name, f.name}] {
				t.Errorf("signed %s, checking %s: accepted=%v, want %v (%v)", pl.name, f.name, got, !got, err)
			}
		}
	}
	// Encrypted assertions, where the assertion's signature is inside.
	keyPEM, certPEM, _ := saml.GenerateKeyPair("cc.example")
	k, c, err := saml.ParseKeyPair(keyPEM, certPEM)
	if err != nil {
		t.Fatal(err)
	}
	base.Key, base.Cert = k, c
	for _, pl := range []struct {
		name         string
		signA, signR bool
	}{{"response", false, true}, {"assertion", true, false}, {"both", true, true}} {
		for _, f := range flagSets {
			p := idp.Defaults(entityID, acs, reqID, now)
			a := samltest.Assertion(p)
			if pl.signA {
				a = idp.Sign(t, a, p.AssertionID, samltest.SignOpts{})
			}
			doc := samltest.Response(p, samltest.EncryptWith(t, a, c, samltest.AES256GCM, samltest.EncryptOpts{}))
			if pl.signR {
				doc = idp.Sign(t, doc, p.ResponseID, samltest.SignOpts{})
			}
			sp := withFlags(base, f.resp, f.asrt)
			_, err := sp.ParseResponse(samltest.Encode(doc), reqID, now)
			if got := err == nil; got != want[key{pl.name, f.name}] {
				t.Errorf("encrypted, signed %s, checking %s: accepted=%v, want %v (%v)", pl.name, f.name, got, !got, err)
			}
		}
	}
}

func TestEncryptedAssertion(t *testing.T) {
	idp := samltest.New(t)
	sp := newSP(t, idp)
	keyPEM, certPEM, err := saml.GenerateKeyPair("cc.example")
	if err != nil {
		t.Fatal(err)
	}
	if sp.Key, sp.Cert, err = saml.ParseKeyPair(keyPEM, certPEM); err != nil {
		t.Fatal(err)
	}
	// Key transports, each with every content encryption.
	transports := []struct {
		name string
		o    samltest.EncryptOpts
		ok   bool
	}{
		{"rsa-oaep-mgf1p, SHA-1 digest", samltest.EncryptOpts{}, true},
		{"rsa-oaep-mgf1p, SHA-256 digest", samltest.EncryptOpts{SHA256: true}, true},
		{"xmlenc11 rsa-oaep, SHA-1 digest", samltest.EncryptOpts{OAEP11: true}, true},
		{"xmlenc11 rsa-oaep, SHA-256 digest, MGF1-SHA-256", samltest.EncryptOpts{OAEP11: true, SHA256: true, MGF256: true}, true},
	}
	algs := []struct {
		alg string
		ok  bool
	}{{samltest.AES128GCM, true}, {samltest.AES192GCM, true}, {samltest.AES256GCM, true},
		{samltest.AES128CBC, true}, {samltest.AES192CBC, true}, {samltest.AES256CBC, true}}
	for _, tr := range transports {
		for _, al := range algs {
			name := tr.name + ", " + al.alg
			p := idp.Defaults(entityID, acs, reqID, now)
			// Signed inside the encryption (Azure's way).
			doc := samltest.Response(p, samltest.EncryptWith(t, idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{}), sp.Cert, al.alg, tr.o))
			a, err := sp.ParseResponse(samltest.Encode(doc), reqID, now)
			if ok := tr.ok && al.ok; (err == nil) != ok {
				t.Errorf("%s: accepted=%v, want %v (%v)", name, err == nil, ok, err)
			} else if err == nil && a.NameID != "Alice" {
				t.Errorf("%s: %+v", name, a)
			}
		}
	}
	p := idp.Defaults(entityID, acs, reqID, now)
	signed := idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{})
	// PKCS#1 v1.5 key transport is refused by name, before any decryption.
	v15 := samltest.Response(p, samltest.EncryptWith(t, signed, sp.Cert, samltest.AES256GCM, samltest.EncryptOpts{RSA15: true}))
	if err := refused(t, sp, "rsa-1_5", v15, reqID); !strings.Contains(err.Error(), "only RSA-OAEP") {
		t.Fatalf("rsa-1_5: %v", err)
	}
	// Triple DES is refused by name too.
	des := strings.Replace(samltest.EncryptWith(t, signed, sp.Cert, samltest.AES128CBC, samltest.EncryptOpts{}), samltest.AES128CBC, "http://www.w3.org/2001/04/xmlenc#tripledes-cbc", 1)
	if err := refused(t, sp, "tripledes-cbc", samltest.Response(p, des), reqID); !strings.Contains(err.Error(), "unsupported assertion encryption") {
		t.Fatalf("tripledes-cbc: %v", err)
	}

	// Every failure to decrypt is the same error, whatever the cause.
	tamper := func(enc string) string { // a character on the first line of the last CipherValue
		i := strings.LastIndex(enc, "<xenc:CipherValue>") + len("<xenc:CipherValue>") + 10
		c := "A"
		if enc[i] == 'A' {
			c = "B"
		}
		return enc[:i] + c + enc[i+1:]
	}
	tamperLast := func(enc string) string { // a character in the last block, before the padding
		i := strings.LastIndex(enc, "</xenc:CipherValue>") - 6
		c := "A"
		if enc[i] == 'A' {
			c = "B"
		}
		return enc[:i] + c + enc[i+1:]
	}
	tamperKey := func(enc string) string { // the wrapped key
		i := strings.Index(enc, "<xenc:CipherValue>") + len("<xenc:CipherValue>") + 10
		c := "A"
		if enc[i] == 'A' {
			c = "B"
		}
		return enc[:i] + c + enc[i+1:]
	}
	otherKeyPEM, otherCertPEM, _ := saml.GenerateKeyPair("other")
	_, otherCert, err := saml.ParseKeyPair(otherKeyPEM, otherCertPEM)
	if err != nil {
		t.Fatal(err)
	}
	noKey := *sp
	noKey.Key = nil
	causes := map[string]struct {
		sp  *saml.SP
		doc string
	}{
		"tampered GCM ciphertext": {sp, samltest.Response(p, tamper(samltest.EncryptWith(t, signed, sp.Cert, samltest.AES256GCM, samltest.EncryptOpts{})))},
		"tampered CBC ciphertext": {sp, samltest.Response(p, tamperLast(samltest.EncryptWith(t, signed, sp.Cert, samltest.AES256CBC, samltest.EncryptOpts{})))},
		"tampered wrapped key":    {sp, samltest.Response(p, tamperKey(samltest.EncryptWith(t, signed, sp.Cert, samltest.AES256GCM, samltest.EncryptOpts{})))},
		"another SP's key":        {sp, samltest.Response(p, samltest.EncryptWith(t, signed, otherCert, samltest.AES256GCM, samltest.EncryptOpts{}))},
		"no SP key":               {&noKey, samltest.Response(p, samltest.EncryptWith(t, signed, sp.Cert, samltest.AES256GCM, samltest.EncryptOpts{}))},
	}
	msg := ""
	for name, c := range causes {
		err := refused(t, c.sp, name, c.doc, reqID)
		if msg == "" {
			msg = err.Error()
		}
		if err.Error() != msg {
			t.Errorf("%s: error %q, want the same as the others (%q)", name, err, msg)
		}
	}
	if !strings.Contains(msg, "could not be decrypted") {
		t.Fatalf("decryption error %q", msg)
	}
}

func TestRejectsExpiredAndWrongAudience(t *testing.T) {
	idp := samltest.New(t)
	sp := newSP(t, idp)
	for name, c := range map[string]struct {
		mut func(*samltest.Params)
		req string
	}{
		"expired":        {func(p *samltest.Params) { p.Now, p.NotOnOrAfter = now.Add(-time.Hour), now.Add(-10*time.Minute) }, reqID},
		"wrong audience": {func(p *samltest.Params) { p.Audience = "https://other.example/sp" }, reqID},
		"InResponseTo":   {func(p *samltest.Params) { p.InResponseTo = "_other" }, reqID},
		"unrequested":    {func(p *samltest.Params) {}, ""},
	} {
		for _, f := range flagSets {
			p := idp.Defaults(entityID, acs, reqID, now)
			c.mut(&p)
			refused(t, withFlags(sp, f.resp, f.asrt), name+", "+f.name, build(t, idp, p, true, true), c.req)
		}
	}
}
