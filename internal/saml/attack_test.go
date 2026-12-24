package saml_test

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"math/big"
	"regexp"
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
	// Encrypted, and no signature inside or out.
	keyPEM, certPEM, _ := saml.GenerateKeyPair("cc.example")
	base.Key, base.Cert, _ = saml.ParseKeyPair(keyPEM, certPEM)
	enc := samltest.Response(p, samltest.Encrypt(t, samltest.Assertion(p), base.Cert, samltest.AES256GCM, false))
	for _, f := range flagSets {
		if err := refused(t, withFlags(base, f.resp, f.asrt), "encrypted, "+f.name, enc, reqID); !strings.Contains(err.Error(), "signed") {
			t.Errorf("encrypted, %s: %v", f.name, err)
		}
	}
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
	// Key transports, each with every content encryption. ok is the
	// outcome now; the rows marked stricter were accepted by the
	// hand-written code: gosaml2 decrypts RSA-OAEP with one hash for the
	// digest and MGF1, knows SHA-256 only by a non-standard identifier
	// (xmldsig#sha256, not xmlenc#sha256), and has no AES-192-CBC.
	transports := []struct {
		name string
		o    samltest.EncryptOpts
		ok   bool
	}{
		{"rsa-oaep-mgf1p, SHA-1 digest", samltest.EncryptOpts{}, true},
		{"rsa-oaep-mgf1p, SHA-256 digest", samltest.EncryptOpts{SHA256: true}, false},                                              // stricter
		{"xmlenc11 rsa-oaep, SHA-1 digest", samltest.EncryptOpts{OAEP11: true}, true},                                              //
		{"xmlenc11 rsa-oaep, SHA-1 digest, MGF1-SHA-256", samltest.EncryptOpts{OAEP11: true, MGF256: true}, false},                 // stricter
		{"xmlenc11 rsa-oaep, SHA-256 digest, MGF1-SHA-256", samltest.EncryptOpts{OAEP11: true, SHA256: true, MGF256: true}, false}, // stricter
	}
	algs := []struct {
		alg string
		ok  bool
	}{{samltest.AES128GCM, true}, {samltest.AES192GCM, true}, {samltest.AES256GCM, true},
		{samltest.AES128CBC, true}, {samltest.AES192CBC, false} /* stricter */, {samltest.AES256CBC, true}}
	for _, tr := range transports {
		for _, al := range algs {
			name := tr.name + ", " + al.alg
			p := idp.Defaults(entityID, acs, reqID, now)
			// Signed inside the encryption (Azure's way).
			doc := samltest.Response(p, samltest.EncryptWith(t, idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{}), sp.Cert, al.alg, tr.o))
			a, err := sp.ParseResponse(samltest.Encode(doc), reqID, now)
			ok := tr.ok && al.ok
			if !ok && err != nil && err.Error() != "the encrypted assertion could not be decrypted" {
				t.Errorf("%s: %v, want the decryption error", name, err)
			}
			if (err == nil) != ok {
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

	// gosaml2 reads the encrypted assertion namespace-blind, the last of
	// repeated elements winning and an empty inline key falling back to a
	// detached one. Each of these would have it use PKCS#1 v1.5 or Triple
	// DES; each is refused by the shape checks, which run before any RSA
	// operation (a failure past them is the decryption error, never these).
	oaep := samltest.EncryptWith(t, signed, sp.Cert, samltest.AES128CBC, samltest.EncryptOpts{})
	v15enc := samltest.EncryptWith(t, signed, sp.Cert, samltest.AES128CBC, samltest.EncryptOpts{RSA15: true})
	const rsa15, oaepAlg = `Algorithm="http://www.w3.org/2001/04/xmlenc#rsa-1_5"`, `Algorithm="http://www.w3.org/2001/04/xmlenc#rsa-oaep-mgf1p"`
	ekStart, ekEnd := strings.Index(v15enc, "<xenc:EncryptedKey>"), strings.Index(v15enc, "</xenc:EncryptedKey>")+len("</xenc:EncryptedKey>")
	detachedV15 := strings.Replace(v15enc[ekStart:ekEnd], "<xenc:EncryptedKey>", `<xenc:EncryptedKey xmlns:xenc="http://www.w3.org/2001/04/xmlenc#">`, 1)
	firstCV := strings.Index(oaep, "<xenc:CipherValue>") + len("<xenc:CipherValue>")
	emptyInline := oaep[:firstCV] + oaep[firstCV+strings.Index(oaep[firstCV:], "</xenc:CipherValue>"):]
	for name, doc := range map[string]string{
		"foreign EncryptionMethod with rsa-1_5 beside the key's": strings.Replace(v15enc, "<xenc:EncryptionMethod "+rsa15+"/>",
			"<xenc:EncryptionMethod "+oaepAlg+"/><z:EncryptionMethod xmlns:z=\"urn:z\" "+rsa15+"/>", 1),
		"foreign EncryptionMethod with tripledes-cbc beside the data's": strings.Replace(oaep, `<xenc:EncryptionMethod Algorithm="`+samltest.AES128CBC+`"/>`,
			`<xenc:EncryptionMethod Algorithm="`+samltest.AES128CBC+`"/><z:EncryptionMethod xmlns:z="urn:z" Algorithm="http://www.w3.org/2001/04/xmlenc#tripledes-cbc"/>`, 1),
		"empty inline CipherValue and a detached rsa-1_5 key": strings.Replace(emptyInline, "</saml:EncryptedAssertion>", detachedV15+"</saml:EncryptedAssertion>", 1),
		"detached rsa-1_5 key beside an inline one":           strings.Replace(oaep, "</saml:EncryptedAssertion>", detachedV15+"</saml:EncryptedAssertion>", 1),
		"foreign EncryptedKey with rsa-1_5 in the KeyInfo": strings.Replace(oaep, "</ds:KeyInfo>",
			`<z:EncryptedKey xmlns:z="urn:z"><z:EncryptionMethod `+rsa15+`/></z:EncryptedKey></ds:KeyInfo>`, 1),
		"foreign KeyInfo beside EncryptedData's": strings.Replace(oaep, "</ds:KeyInfo>", `</ds:KeyInfo><z:KeyInfo xmlns:z="urn:z"/>`, 1),
		"empty inline CipherValue":               emptyInline,
	} {
		if doc == oaep || doc == v15enc {
			t.Fatalf("%s: bad fixture", name)
		}
		err := refused(t, sp, name, samltest.Response(p, doc), reqID)
		if err.Error() == "the encrypted assertion could not be decrypted" || !regexp.MustCompile(`unsupported|exactly one|inline CipherValue`).MatchString(err.Error()) {
			t.Errorf("%s: %v, want a refusal by the shape checks", name, err)
		}
	}

	// A content key of another length than the algorithm's (gosaml2 would
	// take any AES key), and base64 indented with spaces.
	for name, doc := range map[string]string{
		"AES-128 with a 32-byte key": samltest.EncryptWith(t, signed, sp.Cert, samltest.AES128GCM, samltest.EncryptOpts{KeyLen: 32}),
		"AES-256 with a 16-byte key": samltest.EncryptWith(t, signed, sp.Cert, samltest.AES256CBC, samltest.EncryptOpts{KeyLen: 16}),
		"CipherValue indented":       strings.ReplaceAll(samltest.EncryptWith(t, signed, sp.Cert, samltest.AES256GCM, samltest.EncryptOpts{}), "\n", "\n  "),
	} {
		if err := refused(t, sp, name, samltest.Response(p, doc), reqID); err.Error() != "the encrypted assertion could not be decrypted" {
			t.Errorf("%s: %v, want the decryption error", name, err)
		}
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

// TestNowRefused lists inputs the hand-written code accepted and the
// libraries refuse: the stricter rows of the CHANGELOG's Removed section.
func TestNowRefused(t *testing.T) {
	idp := samltest.New(t)
	p := idp.Defaults(entityID, acs, reqID, now)

	// ECDSA signatures in the XML Signature form, r and s side by side:
	// goxmldsig reads only ASN.1 DER.
	ec := samltest.NewECDSA(t)
	doc := toRawECDSA(t, build(t, ec, ec.Defaults(entityID, acs, reqID, now), true, false))
	if err := refused(t, newSP(t, ec), "ECDSA r||s", doc, reqID); !strings.Contains(err.Error(), "ECDSA verification failure") || !strings.Contains(err.Error(), "DER form") {
		t.Fatalf("ECDSA r||s: %v", err)
	}

	// An identity provider certificate outside its validity.
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "expired idp"},
		NotBefore: now.AddDate(-2, 0, 0), NotAfter: now.AddDate(-1, 0, 0)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	cert, _ := x509.ParseCertificate(der)
	old := &samltest.IdP{EntityID: idp.EntityID, SSOURL: idp.SSOURL, Key: k, Cert: cert}
	sp := newSP(t, idp)
	sp.IdP.Certs = []*x509.Certificate{cert}
	if err := refused(t, sp, "expired certificate", build(t, old, p, true, true), reqID); !strings.Contains(err.Error(), "is valid now") {
		t.Fatalf("expired certificate: %v", err)
	}

	// No KeyInfo while the metadata has two signing certificates.
	other := samltest.New(t)
	sp = newSP(t, idp)
	sp.IdP.Certs = append(sp.IdP.Certs, other.Cert)
	a := idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{NoKeyInfo: true})
	if err := refused(t, sp, "no KeyInfo, two certificates", samltest.Response(p, a), reqID); !strings.Contains(err.Error(), "Missing x509 Element") {
		t.Fatalf("no KeyInfo, two certificates: %v", err)
	}
	// A KeyInfo without an X509Certificate, and one whose first certificate
	// is not in the metadata (goxmldsig takes the first).
	a = idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{})
	noCert := regexp.MustCompile(`(?s)<ds:X509Data>.*</ds:X509Data>`).ReplaceAllString(a, "<ds:KeyName>idp</ds:KeyName>")
	if err := refused(t, newSP(t, idp), "KeyInfo without X509Certificate", samltest.Response(p, noCert), reqID); !strings.Contains(err.Error(), "missing X509Certificate") {
		t.Fatalf("KeyInfo without X509Certificate: %v", err)
	}
	otherFirst := strings.Replace(a, "<ds:X509Data>", "<ds:X509Data><ds:X509Certificate>"+other.CertB64()+"</ds:X509Certificate>", 1)
	if err := refused(t, newSP(t, idp), "unknown first certificate", samltest.Response(p, otherFirst), reqID); !strings.Contains(err.Error(), "Could not verify certificate") {
		t.Fatalf("unknown first certificate: %v", err)
	}
	mustOK(t, newSP(t, idp), samltest.Response(p, a), reqID) // with one it is that one

	// A signature in a position the SP does not require is verified too.
	sp = withFlags(newSP(t, idp), true, false)
	a = other.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{}) // another key
	doc = idp.Sign(t, samltest.Response(p, a), p.ResponseID, samltest.SignOpts{})
	refused(t, sp, "unchecked assertion signature by another key", doc, reqID)
	a = idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{SHA1: true})
	doc = idp.Sign(t, samltest.Response(p, a), p.ResponseID, samltest.SignOpts{})
	refused(t, sp, "unchecked SHA-1 assertion signature", doc, reqID)

	// Base64 wrapped with spaces as well as line breaks.
	a = idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{})
	i := strings.Index(a, "<ds:SignatureValue>") + len("<ds:SignatureValue>")
	j := i + strings.Index(a[i:], "\n")
	mustOK(t, newSP(t, idp), samltest.Response(p, a), reqID)
	refused(t, newSP(t, idp), "indented SignatureValue", samltest.Response(p, a[:j]+"\n    "+a[j+1:]), reqID)

	// Encrypted to an SP certificate outside its validity.
	sp = newSP(t, idp)
	sp.Key, _ = rsa.GenerateKey(rand.Reader, 2048)
	der, _ = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &sp.Key.PublicKey, sp.Key)
	sp.Cert, _ = x509.ParseCertificate(der)
	enc := samltest.Encrypt(t, idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{}), sp.Cert, samltest.AES256GCM, false)
	if err := refused(t, sp, "expired SP certificate", samltest.Response(p, enc), reqID); !strings.Contains(err.Error(), "spCertificate") {
		t.Fatalf("expired SP certificate: %v", err)
	}
}

// TestStillRefused lists inputs goxmldsig alone would accept and this
// package refused before the move and still refuses.
func TestStillRefused(t *testing.T) {
	idp := samltest.New(t)
	sp := newSP(t, idp)
	p := idp.Defaults(entityID, acs, reqID, now)
	for name, c := range map[string]struct {
		o    samltest.SignOpts
		want string
	}{
		"inclusive canonicalization": {samltest.SignOpts{Inclusive: true}, "only exclusive canonicalization"},
		"RSA-SHA512":                 {samltest.SignOpts{SHA512: true}, "unsupported signature method"},
	} {
		mustFail(t, sp, name, samltest.Response(p, idp.Sign(t, samltest.Assertion(p), p.AssertionID, c.o)), reqID, c.want)
	}
	signedA := idp.Sign(t, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{})
	// An Object beside SignedInfo, which goxmldsig leaves alone.
	doc := strings.Replace(signedA, "</ds:SignatureValue>", "</ds:SignatureValue><ds:Object/>", 1)
	mustFail(t, sp, "object", samltest.Response(p, doc), reqID, "unsupported <Object>")
	// The response's signature further down, where goxmldsig would find it.
	signedR := idp.Sign(t, samltest.Response(p, samltest.Assertion(p)), p.ResponseID, samltest.SignOpts{})
	sigStart, sigEnd := strings.Index(signedR, "<ds:Signature"), strings.Index(signedR, "</ds:Signature>")+len("</ds:Signature>")
	moved := signedR[:sigStart] + signedR[sigEnd:]
	moved = strings.Replace(moved, "<samlp:Status>", "<samlp:Extensions>"+signedR[sigStart:sigEnd]+"</samlp:Extensions><samlp:Status>", 1)
	mustFail(t, sp, "signature under Extensions", moved, reqID, "signature where none belongs")
	// A deflated Response, which gosaml2 would inflate.
	var z bytes.Buffer
	w, _ := flate.NewWriter(&z, flate.BestCompression)
	w.Write([]byte(build(t, idp, p, true, true)))
	w.Close()
	if _, err := sp.ParseResponse(base64.StdEncoding.EncodeToString(z.Bytes()), reqID, now); err == nil {
		t.Fatal("deflated response accepted")
	}
}

// toRawECDSA rewrites doc's ECDSA SignatureValues from ASN.1 DER to r||s.
func toRawECDSA(t *testing.T, doc string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)<ds:SignatureValue>(.*?)</ds:SignatureValue>`)
	return re.ReplaceAllStringFunc(doc, func(m string) string {
		b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(re.FindStringSubmatch(m)[1]), ""))
		if err != nil {
			t.Fatal(err)
		}
		var sig struct{ R, S *big.Int }
		if _, err := asn1.Unmarshal(b, &sig); err != nil {
			t.Fatal(err)
		}
		raw := make([]byte, 64)
		sig.R.FillBytes(raw[:32])
		sig.S.FillBytes(raw[32:])
		return "<ds:SignatureValue>" + base64.StdEncoding.EncodeToString(raw) + "</ds:SignatureValue>"
	})
}

func TestCertificateWarnings(t *testing.T) {
	idp := samltest.New(t)
	sp := newSP(t, idp)
	keyPEM, certPEM, _ := saml.GenerateKeyPair("cc.example")
	sp.Key, sp.Cert, _ = saml.ParseKeyPair(keyPEM, certPEM)
	if w := sp.CertificateWarnings(now); len(w) != 0 {
		t.Fatalf("valid certificates: %q", w)
	}
	later := now.AddDate(20, 0, 0) // past both certificates
	w := strings.Join(sp.CertificateWarnings(later), "\n")
	for _, want := range []string{"spCertificate", "identity provider signing certificate " + saml.Fingerprint(idp.Cert)} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings lack %q:\n%s", want, w)
		}
	}
	ec := samltest.NewECDSA(t)
	if w := strings.Join(newSP(t, ec).CertificateWarnings(now), "\n"); !strings.Contains(w, "is ECDSA") {
		t.Errorf("ECDSA: %q", w)
	}
}
