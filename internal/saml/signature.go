package saml

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/russellhaering/goxmldsig/etreeutils"
)

// Enveloped XML Signatures (https://www.w3.org/TR/xmldsig-core1/) are
// verified by goxmldsig against the identity provider's metadata
// certificates, valid at the time of the login. Before that, vet keeps the
// shape this package always required, which goxmldsig would accept more
// loosely: one Reference to the signed element's own ID, the
// enveloped-signature transform then exclusive canonicalization,
// RSA-SHA256 or ECDSA-SHA256 (RSA-SHA1 and SHA-1 digests only when
// allowed), nothing but SignedInfo, SignatureValue and KeyInfo.

const (
	algEnveloped       = "http://www.w3.org/2000/09/xmldsig#enveloped-signature"
	algExcC14N         = "http://www.w3.org/2001/10/xml-exc-c14n#"
	algExcC14NComments = "http://www.w3.org/2001/10/xml-exc-c14n#WithComments"
	algRSASHA256       = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"
	algRSASHA1         = "http://www.w3.org/2000/09/xmldsig#rsa-sha1"
	algECDSASHA256     = "http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha256"
	algSHA256          = "http://www.w3.org/2001/04/xmlenc#sha256"
	algSHA1            = "http://www.w3.org/2000/09/xmldsig#sha1"
)

var (
	errSignature   = errors.New("the signature does not verify")
	errUnknownCert = errors.New("it is signed with a certificate that is not in the identity provider's metadata")
)

// verifier checks signatures against the pinned certificates.
type verifier struct {
	certs     []*x509.Certificate
	allowSHA1 bool
	now       time.Time
}

// verify checks sig, an enveloped ds:Signature child of target, and returns
// the element goxmldsig verified: target as the signature covers it,
// without sig, read again from the canonical bytes. The caller reads
// nothing else, so a node the signature does not cover is never consumed.
//
// vet checks sig, while goxmldsig picks the signature it verifies itself
// (the first below target that references target's ID). They are the same
// one only because ParseResponse allows a single signature on the Response
// and one on the assertion, and vets and verifies both: keep it that way.
func (v verifier) verify(target, sig *etree.Element) (*etree.Element, error) {
	if err := v.vet(target, sig); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(v.certs, func(c *x509.Certificate) bool { return validAt(c, v.now) }) {
		return nil, errors.New("no signing certificate in the identity provider's metadata is valid now: update the metadata")
	}
	// Verified on its own, with the namespaces in scope declared on it.
	ns, err := etreeutils.NSBuildParentContext(target)
	if err != nil {
		return nil, err
	}
	el, err := etreeutils.NSDetatch(ns, target)
	if err != nil {
		return nil, err
	}
	ctx := dsig.NewDefaultValidationContext(&dsig.MemoryX509CertificateStore{Roots: v.certs})
	ctx.Clock = dsig.NewFakeClockAt(v.now)
	out, err := ctx.Validate(el)
	if err != nil {
		hint := ""
		if sm := methodOf(sig); sm == algECDSASHA256 {
			hint = "; ECDSA signatures are read in ASN.1 DER form only"
		}
		return nil, fmt.Errorf("%w (%v%s)", errSignature, err, hint)
	}
	return out, nil
}

// vet refuses a signature of a shape or algorithm this package does not
// accept, before goxmldsig sees it.
func (v verifier) vet(target, sig *etree.Element) error {
	id, _ := attr(target, "ID")
	if id == "" {
		return errors.New("the signed element has no ID")
	}
	kids, err := elements(sig)
	if err != nil {
		return err
	}
	if len(kids) < 2 || !is(kids[0], nsDS, "SignedInfo") || !is(kids[1], nsDS, "SignatureValue") {
		return errors.New("the signature lacks SignedInfo or SignatureValue")
	}
	for i, k := range kids[2:] {
		if i > 0 || !is(k, nsDS, "KeyInfo") {
			return fmt.Errorf("the signature has an unsupported <%s> element", k.Tag)
		}
		if err := v.knownCert(k); err != nil {
			return err
		}
	}
	si, err := elements(kids[0])
	if err != nil {
		return err
	}
	if len(si) != 3 || !is(si[0], nsDS, "CanonicalizationMethod") || !is(si[1], nsDS, "SignatureMethod") {
		return errors.New("SignedInfo is malformed")
	}
	if err := c14nOf(si[0]); err != nil {
		return err
	}
	switch sm, _ := attr(si[1], "Algorithm"); {
	case sm == algRSASHA256 || sm == algECDSASHA256:
	case sm == algRSASHA1 && v.allowSHA1:
	case sm == algRSASHA1:
		return errors.New("the signature uses RSA-SHA1, which is refused (allowSHA1Signatures is off)")
	default:
		return fmt.Errorf("unsupported signature method %q", sm)
	}
	if k := si[1].ChildElements(); len(k) > 0 {
		return errors.New("SignatureMethod has unsupported parameters")
	}
	r := si[2]
	if !is(r, nsDS, "Reference") {
		return errors.New("the signature must have exactly one Reference")
	}
	if uri, _ := attr(r, "URI"); uri != "#"+id {
		return errors.New("the signature covers another element than the one it is in")
	}
	rk, err := elements(r)
	if err != nil {
		return err
	}
	if len(rk) != 3 || !is(rk[0], nsDS, "Transforms") || !is(rk[1], nsDS, "DigestMethod") || !is(rk[2], nsDS, "DigestValue") {
		return errors.New("the Reference is malformed")
	}
	tf, err := elements(rk[0])
	if err != nil {
		return err
	}
	if len(tf) != 2 || !is(tf[0], nsDS, "Transform") || !is(tf[1], nsDS, "Transform") {
		return errors.New("the Reference must have the enveloped-signature and exclusive canonicalization transforms")
	}
	if alg, _ := attr(tf[0], "Algorithm"); alg != algEnveloped {
		return errors.New("the Reference must have the enveloped-signature and exclusive canonicalization transforms")
	}
	if len(tf[0].ChildElements()) > 0 {
		return errors.New("the enveloped-signature transform has unsupported parameters")
	}
	if err := c14nOf(tf[1]); err != nil {
		return err
	}
	switch dm, _ := attr(rk[1], "Algorithm"); {
	case dm == algSHA256:
	case dm == algSHA1 && v.allowSHA1:
	case dm == algSHA1:
		return errors.New("the signature uses a SHA-1 digest, which is refused (allowSHA1Signatures is off)")
	default:
		return fmt.Errorf("unsupported digest method %q", dm)
	}
	return nil
}

// c14nOf refuses a CanonicalizationMethod or Transform that is not
// exclusive canonicalization with an optional InclusiveNamespaces.
func c14nOf(e *etree.Element) error {
	switch alg, _ := attr(e, "Algorithm"); alg {
	case algExcC14N, algExcC14NComments:
	default:
		return fmt.Errorf("unsupported canonicalization %q (only exclusive canonicalization is)", alg)
	}
	kids, err := elements(e)
	if err != nil {
		return err
	}
	for i, k := range kids {
		if i > 0 || !is(k, nsEC, "InclusiveNamespaces") {
			return fmt.Errorf("unsupported <%s> in a canonicalization method", k.Tag)
		}
	}
	return nil
}

// knownCert refuses a KeyInfo whose X.509 certificates are all unknown: a
// signature made with another key would fail anyway, but this names why.
func (v verifier) knownCert(ki *etree.Element) error {
	var certs [][]byte
	var bad bool
	walk(ki, func(n *etree.Element) {
		if is(n, nsDS, "X509Certificate") {
			b, err := decode64(content(n))
			bad = bad || err != nil
			certs = append(certs, b)
		}
	})
	if bad {
		return errors.New("a KeyInfo certificate is not base64")
	}
	if len(certs) == 0 {
		return nil
	}
	for _, b := range certs {
		if slices.ContainsFunc(v.certs, func(c *x509.Certificate) bool { return bytes.Equal(c.Raw, b) }) {
			return nil
		}
	}
	return errUnknownCert
}

// methodOf is the SignatureMethod of a vetted signature.
func methodOf(sig *etree.Element) string {
	for _, si := range children(sig, nsDS, "SignedInfo") {
		for _, m := range children(si, nsDS, "SignatureMethod") {
			a, _ := attr(m, "Algorithm")
			return a
		}
	}
	return ""
}

func validAt(c *x509.Certificate, t time.Time) bool {
	return !t.Before(c.NotBefore) && !t.After(c.NotAfter)
}

// CertificateWarnings names what in sp's certificates makes logins fail at
// now, for the log when the realm is loaded: the SP certificate or an
// identity provider signing certificate outside its validity, and identity
// provider ECDSA certificates, whose signatures are read in ASN.1 DER form
// only (not the XML Signature r||s form).
func (sp *SP) CertificateWarnings(now time.Time) []string {
	var out []string
	span := func(c *x509.Certificate) string {
		return c.NotBefore.UTC().Format(time.RFC3339) + " to " + c.NotAfter.UTC().Format(time.RFC3339)
	}
	if sp.Cert != nil && !validAt(sp.Cert, now) {
		out = append(out, "the service provider certificate (spCertificate) is valid from "+span(sp.Cert)+
			", not now: encrypted assertions are refused; generate a new key pair")
	}
	if sp.IdP != nil {
		for _, c := range sp.IdP.Certs {
			if !validAt(c, now) {
				out = append(out, "the identity provider signing certificate "+Fingerprint(c)+" is valid from "+span(c)+
					", not now: responses signed with it are refused; update the metadata")
			}
			if _, ok := c.PublicKey.(*ecdsa.PublicKey); ok {
				out = append(out, "the identity provider signing certificate "+Fingerprint(c)+
					" is ECDSA: its signatures are accepted in ASN.1 DER form only, not the XML Signature r||s form")
			}
		}
	}
	return out
}
