// Package samltest is a test identity provider: a key pair, its metadata,
// and builders for signed and encrypted SAML Responses. Signatures are made
// with goxmldsig's SigningContext and encryption with the standard library,
// the documents built with etree.
package samltest

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/russellhaering/goxmldsig/etreeutils"
)

// IdP is a test identity provider.
type IdP struct {
	EntityID string
	SSOURL   string
	Key      crypto.Signer
	Cert     *x509.Certificate
}

// New returns an identity provider with an RSA-2048 key.
func New(t testing.TB) *IdP {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return withKey(t, k)
}

// NewECDSA returns an identity provider with a P-256 key.
func NewECDSA(t testing.TB) *IdP {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return withKey(t, k)
}

func withKey(t testing.TB, k crypto.Signer) *IdP {
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "test idp"},
		NotBefore: time.Now().AddDate(-1, 0, 0), NotAfter: time.Now().AddDate(1, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &IdP{EntityID: "https://idp.example/realms/corp", SSOURL: "https://idp.example/sso", Key: k, Cert: c}
}

// CertB64 is the certificate as metadata and KeyInfo carry it.
func (i *IdP) CertB64() string { return base64.StdEncoding.EncodeToString(i.Cert.Raw) }

// Metadata is the identity provider's metadata.
func (i *IdP) Metadata() string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" xmlns:ds="http://www.w3.org/2000/09/xmldsig#" entityID="` + i.EntityID + `">
  <md:IDPSSODescriptor WantAuthnRequestsSigned="false" protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
    <md:KeyDescriptor use="signing"><ds:KeyInfo><ds:X509Data><ds:X509Certificate>` + wrap(i.CertB64()) + `</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>
    <md:NameIDFormat>urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified</md:NameIDFormat>
    <md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="` + i.SSOURL + `/post"/>
    <md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="` + i.SSOURL + `"/>
  </md:IDPSSODescriptor>
</md:EntityDescriptor>
`
}

// wrap breaks base64 into 64-column lines, as many identity providers do.
func wrap(s string) string {
	var b strings.Builder
	for len(s) > 64 {
		b.WriteString(s[:64] + "\n")
		s = s[64:]
	}
	b.WriteString(s)
	return b.String()
}

// SignOpts shape a signature.
type SignOpts struct {
	SHA1         bool   // RSA-SHA1 and a SHA-1 digest
	WithComments bool   // the WithComments canonicalization algorithms
	PrefixList   string // InclusiveNamespaces of the Reference's canonicalization
	NoKeyInfo    bool
	DSPrefix     string // the XML Signature prefix; "ds" when empty, "-" for the default namespace
	Inclusive    bool   // inclusive canonicalization 1.1 (which the verifier refuses)
	SHA512       bool   // RSA-SHA512 and a SHA-512 digest (which the verifier refuses)
}

var issuerEnd = regexp.MustCompile(`</([A-Za-z0-9_.-]+:)?Issuer>`)

// Sign returns doc with an enveloped signature on the element whose ID is
// id, placed right after that element's Issuer. The rest of doc is left
// as written.
func (i *IdP) Sign(t testing.TB, doc, id string, o SignOpts) string {
	t.Helper()
	at := strings.Index(doc, `ID="`+id+`"`)
	if at < 0 {
		t.Fatalf("no element with ID %s", id)
	}
	loc := issuerEnd.FindStringIndex(doc[at:])
	if loc == nil {
		t.Fatalf("element %s has no Issuer", id)
	}
	pos := at + loc[1]

	d := etree.NewDocument()
	if err := d.ReadFromString(doc); err != nil {
		t.Fatal(err)
	}
	var el *etree.Element
	var find func(*etree.Element)
	find = func(e *etree.Element) {
		if e.SelectAttrValue("ID", "") == id && el == nil {
			el = e
		}
		for _, c := range e.ChildElements() {
			find(c)
		}
	}
	find(d.Root())
	// Signed on its own, with the namespaces in scope declared on it: the
	// verifier canonicalizes it the same way.
	ns, err := etreeutils.NSBuildParentContext(el)
	if err != nil {
		t.Fatal(err)
	}
	el, err = etreeutils.NSDetatch(ns, el)
	if err != nil {
		t.Fatal(err)
	}

	ctx, err := dsig.NewSigningContext(i.Key, [][]byte{i.Cert.Raw})
	if err != nil {
		t.Fatal(err)
	}
	switch o.DSPrefix {
	case "-":
		ctx.Prefix = ""
	case "":
	default:
		ctx.Prefix = o.DSPrefix
	}
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	if o.WithComments {
		ctx.Canonicalizer = dsig.MakeC14N10ExclusiveWithCommentsCanonicalizerWithPrefixList("")
	}
	if o.Inclusive {
		ctx.Canonicalizer = dsig.MakeC14N11Canonicalizer()
	}
	for _, m := range []struct {
		on  bool
		alg string
	}{{o.SHA1, dsig.RSASHA1SignatureMethod}, {o.SHA512, dsig.RSASHA512SignatureMethod}} {
		if !m.on {
			continue
		}
		if err := ctx.SetSignatureMethod(m.alg); err != nil {
			t.Fatal(err)
		}
	}
	pristine := el.Copy() // canonicalization rewrites the element it is given
	sig, err := ctx.ConstructSignature(el, true)
	if err != nil {
		t.Fatal(err)
	}
	if o.PrefixList != "" {
		i.withPrefixList(t, ctx, pristine, sig, o)
	}
	if o.NoKeyInfo {
		sig.RemoveChild(child(sig, "KeyInfo"))
	}
	for _, e := range []*etree.Element{child(sig, "SignatureValue"), child(child(child(sig, "KeyInfo"), "X509Data"), "X509Certificate")} {
		if e != nil {
			e.SetText(wrap(e.Text()))
		}
	}
	out := etree.NewDocument()
	out.SetRoot(sig)
	s, err := out.WriteToString()
	if err != nil {
		t.Fatal(err)
	}
	return doc[:pos] + s + doc[pos:]
}

// withPrefixList gives sig's Reference an InclusiveNamespaces PrefixList,
// which SigningContext does not write, and signs it again.
func (i *IdP) withPrefixList(t testing.TB, ctx *dsig.SigningContext, el, sig *etree.Element, o SignOpts) {
	t.Helper()
	si := child(sig, "SignedInfo")
	ref := child(si, "Reference")
	tf := child(ref, "Transforms").ChildElements()[1]
	in := tf.CreateElement("ec:InclusiveNamespaces")
	in.CreateAttr("xmlns:ec", "http://www.w3.org/2001/10/xml-exc-c14n#")
	in.CreateAttr("PrefixList", o.PrefixList)
	c := dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList(o.PrefixList)
	if o.WithComments {
		c = dsig.MakeC14N10ExclusiveWithCommentsCanonicalizerWithPrefixList(o.PrefixList)
	}
	b, err := c.Canonicalize(el.Copy())
	if err != nil {
		t.Fatal(err)
	}
	h := ctx.Hash.New()
	h.Write(b)
	child(ref, "DigestValue").SetText(base64.StdEncoding.EncodeToString(h.Sum(nil)))
	// SignedInfo as the verifier canonicalizes it: in place, inside the
	// signed element.
	host := el.Copy()
	host.AddChild(sig)
	ns, err := etreeutils.NSBuildParentContext(si)
	if err != nil {
		t.Fatal(err)
	}
	dsi, err := etreeutils.NSDetatch(ns, si)
	if err != nil {
		t.Fatal(err)
	}
	b, err = ctx.Canonicalizer.Canonicalize(dsi)
	if err != nil {
		t.Fatal(err)
	}
	v, err := ctx.SignString(string(b))
	if err != nil {
		t.Fatal(err)
	}
	child(sig, "SignatureValue").SetText(base64.StdEncoding.EncodeToString(v))
	host.RemoveChild(sig)
}

// child is e's first child element with local name tag, or nil.
func child(e *etree.Element, tag string) *etree.Element {
	if e == nil {
		return nil
	}
	for _, c := range e.ChildElements() {
		if c.Tag == tag {
			return c
		}
	}
	return nil
}

// Params describe a Response.
type Params struct {
	ResponseID, AssertionID string
	Issuer                  string // both Issuers
	Destination             string // the Response's; "" leaves it out
	InResponseTo            string // the Response's and the confirmation's; "" leaves them out
	Recipient               string
	Audience                string
	NameID                  string
	Now                     time.Time // IssueInstant; NotBefore is a minute earlier
	NotOnOrAfter            time.Time // the conditions' and the confirmation's
	Status                  string
	Attributes              [][2]string // name, value (repeat a name for several values)
}

// Defaults are a Response for sp's login request reqID at now, for alice
// in group cc-admins.
func (i *IdP) Defaults(entityID, acs, reqID string, now time.Time) Params {
	return Params{ResponseID: "_r" + rnd(), AssertionID: "_a" + rnd(), Issuer: i.EntityID, Destination: acs, InResponseTo: reqID,
		Recipient: acs, Audience: entityID, NameID: "Alice", Now: now, NotOnOrAfter: now.Add(5 * time.Minute),
		Status:     "urn:oasis:names:tc:SAML:2.0:status:Success",
		Attributes: [][2]string{{"email", "alice@example.org"}, {"groups", "cc-admins"}, {"groups", "staff"}, {"givenName", "Alice"}, {"sn", "Liddell"}}}
}

func rnd() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Time formats t as SAML does.
func Time(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// Assertion is p's assertion, unsigned.
func Assertion(p Params) string {
	irt := ""
	if p.InResponseTo != "" {
		irt = ` InResponseTo="` + p.InResponseTo + `"`
	}
	var attrs strings.Builder
	for _, a := range p.Attributes {
		fmt.Fprintf(&attrs, `<saml:Attribute Name="%s" NameFormat="urn:oasis:names:tc:SAML:2.0:attrname-format:basic"><saml:AttributeValue xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="xs:string">%s</saml:AttributeValue></saml:Attribute>`, a[0], a[1])
	}
	return fmt.Sprintf(`<saml:Assertion xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="%s" Version="2.0" IssueInstant="%s">`+
		`<saml:Issuer>%s</saml:Issuer>`+
		`<saml:Subject><saml:NameID Format="urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified">%s</saml:NameID>`+
		`<saml:SubjectConfirmation Method="urn:oasis:names:tc:SAML:2.0:cm:bearer"><saml:SubjectConfirmationData%s NotOnOrAfter="%s" Recipient="%s"/></saml:SubjectConfirmation></saml:Subject>`+
		`<saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions>`+
		`<saml:AuthnStatement AuthnInstant="%s" SessionIndex="_s1"><saml:AuthnContext><saml:AuthnContextClassRef>urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport</saml:AuthnContextClassRef></saml:AuthnContext></saml:AuthnStatement>`+
		`<saml:AttributeStatement>%s</saml:AttributeStatement></saml:Assertion>`,
		p.AssertionID, Time(p.Now), p.Issuer, p.NameID, irt, Time(p.NotOnOrAfter), p.Recipient,
		Time(p.Now.Add(-time.Minute)), Time(p.NotOnOrAfter), p.Audience, Time(p.Now), attrs.String())
}

// Response wraps assertion (signed, encrypted or not) in p's Response.
func Response(p Params, assertion string) string {
	extra := ""
	if p.Destination != "" {
		extra += ` Destination="` + p.Destination + `"`
	}
	if p.InResponseTo != "" {
		extra += ` InResponseTo="` + p.InResponseTo + `"`
	}
	return fmt.Sprintf(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="%s" Version="2.0" IssueInstant="%s"%s>`+
		`<saml:Issuer>%s</saml:Issuer><samlp:Status><samlp:StatusCode Value="%s"/></samlp:Status>%s</samlp:Response>`,
		p.ResponseID, Time(p.Now), extra, p.Issuer, p.Status, assertion)
}

// Encode is the SAMLResponse form value of doc.
func Encode(doc string) string { return base64.StdEncoding.EncodeToString([]byte(doc)) }

// Encryption algorithms for Encrypt.
const (
	AES128CBC = "http://www.w3.org/2001/04/xmlenc#aes128-cbc"
	AES192CBC = "http://www.w3.org/2001/04/xmlenc#aes192-cbc"
	AES256CBC = "http://www.w3.org/2001/04/xmlenc#aes256-cbc"
	AES128GCM = "http://www.w3.org/2009/xmlenc11#aes128-gcm"
	AES192GCM = "http://www.w3.org/2009/xmlenc11#aes192-gcm"
	AES256GCM = "http://www.w3.org/2009/xmlenc11#aes256-gcm"
)

// EncryptOpts shape the key transport of EncryptWith.
type EncryptOpts struct {
	OAEP11 bool // http://www.w3.org/2009/xmlenc11#rsa-oaep instead of rsa-oaep-mgf1p
	SHA256 bool // a SHA-256 OAEP digest instead of SHA-1
	MGF256 bool // with OAEP11: an MGF element naming MGF1 with SHA-256 (else none: MGF1 with SHA-1)
	RSA15  bool // RSA PKCS#1 v1.5 key transport instead of RSA-OAEP
	KeyLen int  // a content key of this many bytes whatever alg says; 0 for alg's
}

// Encrypt returns a saml:EncryptedAssertion holding assertion, encrypted
// with alg under a key transported with RSA-OAEP with SHA-1 (the form
// gosaml2 decrypts; in the XML Encryption 1.1 form when oaep11) to cert's key.
func Encrypt(t testing.TB, assertion string, cert *x509.Certificate, alg string, oaep11 bool) string {
	t.Helper()
	return EncryptWith(t, assertion, cert, alg, EncryptOpts{OAEP11: oaep11})
}

const (
	nsXENC   = "http://www.w3.org/2001/04/xmlenc#"
	nsXENC11 = "http://www.w3.org/2009/xmlenc11#"
	nsDS     = "http://www.w3.org/2000/09/xmldsig#"
)

// EncryptWith returns a saml:EncryptedAssertion holding assertion, encrypted
// with alg under a key transported to cert's key as o says.
func EncryptWith(t testing.TB, assertion string, cert *x509.Certificate, alg string, o EncryptOpts) string {
	t.Helper()
	keyLen := map[string]int{AES128CBC: 16, AES192CBC: 24, AES256CBC: 32, AES128GCM: 16, AES192GCM: 24, AES256GCM: 32}[alg]
	if o.KeyLen != 0 {
		keyLen = o.KeyLen
	}
	cek := make([]byte, keyLen)
	rand.Read(cek)
	c, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	if strings.HasSuffix(alg, "gcm") {
		g, _ := cipher.NewGCM(c)
		nonce := make([]byte, g.NonceSize())
		rand.Read(nonce)
		data = g.Seal(nonce, nonce, []byte(assertion), nil)
	} else {
		// XML Encryption padding: only the last byte, the length, counts.
		pad := aes.BlockSize - len(assertion)%aes.BlockSize
		plain := append([]byte(assertion), make([]byte, pad)...)
		plain[len(plain)-1] = byte(pad)
		data = make([]byte, aes.BlockSize+len(plain))
		rand.Read(data[:aes.BlockSize])
		cipher.NewCBCEncrypter(c, data[:aes.BlockSize]).CryptBlocks(data[aes.BlockSize:], plain)
	}

	ea := etree.NewElement("saml:EncryptedAssertion")
	ed := ea.CreateElement("xenc:EncryptedData")
	ed.CreateAttr("xmlns:xenc", nsXENC)
	ed.CreateAttr("xmlns:ds", nsDS)
	ed.CreateAttr("Type", nsXENC+"Element")
	ed.CreateElement("xenc:EncryptionMethod").CreateAttr("Algorithm", alg)
	ek := ed.CreateElement("ds:KeyInfo").CreateElement("xenc:EncryptedKey")
	m := ek.CreateElement("xenc:EncryptionMethod")
	pub := cert.PublicKey.(*rsa.PublicKey)
	var wrapped []byte
	if o.RSA15 {
		m.CreateAttr("Algorithm", nsXENC+"rsa-1_5")
		wrapped, err = rsa.EncryptPKCS1v15(rand.Reader, pub, cek)
	} else {
		opts := &rsa.OAEPOptions{Hash: crypto.SHA1, MGFHash: crypto.SHA1}
		m.CreateAttr("Algorithm", nsXENC+"rsa-oaep-mgf1p")
		if o.OAEP11 {
			m.CreateAttr("Algorithm", nsXENC11+"rsa-oaep")
		}
		dm := m.CreateElement("ds:DigestMethod")
		dm.CreateAttr("Algorithm", "http://www.w3.org/2000/09/xmldsig#sha1")
		if o.SHA256 {
			opts.Hash = crypto.SHA256
			dm.CreateAttr("Algorithm", nsXENC+"sha256")
		}
		if o.OAEP11 && o.MGF256 {
			opts.MGFHash = crypto.SHA256
			mgf := m.CreateElement("xenc11:MGF")
			mgf.CreateAttr("xmlns:xenc11", nsXENC11)
			mgf.CreateAttr("Algorithm", nsXENC11+"mgf1sha256")
		}
		wrapped, err = rsa.EncryptOAEPWithOptions(rand.Reader, pub, cek, opts)
	}
	if err != nil {
		t.Fatal(err)
	}
	ek.CreateElement("xenc:CipherData").CreateElement("xenc:CipherValue").SetText(wrap(base64.StdEncoding.EncodeToString(wrapped)))
	ed.CreateElement("xenc:CipherData").CreateElement("xenc:CipherValue").SetText(wrap(base64.StdEncoding.EncodeToString(data)))
	d := etree.NewDocument()
	d.SetRoot(ea)
	out, err := d.WriteToString()
	if err != nil {
		t.Fatal(err)
	}
	return out
}
