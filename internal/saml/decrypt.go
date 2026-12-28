package saml

import (
	"crypto/rsa"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/beevik/etree"
	"github.com/russellhaering/gosaml2/types"
	"github.com/russellhaering/goxmldsig/etreeutils"
)

// An EncryptedAssertion (XML Encryption 1.1) is decrypted by gosaml2 with
// the service provider's key: the content key transported with RSA-OAEP,
// the assertion encrypted with AES-GCM or AES-CBC. Before that this package
// refuses what it never accepted and gosaml2 would: RSA PKCS#1 v1.5 key
// transport (Bleichenbacher), Triple DES, more than one key, a content key
// of another length than the algorithm's.
//
// gosaml2 reads the element with encoding/xml, ignoring namespaces, the
// last of repeated elements winning and an empty inline key falling back to
// a detached one. So the checks run twice: vetEncrypted on the tree, which
// refuses every element it does not expect, and vetDecoded on what gosaml2
// unmarshalled, with gosaml2's own choice of key. Every failure past those
// checks is the same error, so the answers are no oracle.

const (
	algAES128CBC = "http://www.w3.org/2001/04/xmlenc#aes128-cbc"
	algAES192CBC = "http://www.w3.org/2001/04/xmlenc#aes192-cbc"
	algAES256CBC = "http://www.w3.org/2001/04/xmlenc#aes256-cbc"
	algAES128GCM = "http://www.w3.org/2009/xmlenc11#aes128-gcm"
	algAES192GCM = "http://www.w3.org/2009/xmlenc11#aes192-gcm"
	algAES256GCM = "http://www.w3.org/2009/xmlenc11#aes256-gcm"
	algRSAOAEP   = "http://www.w3.org/2001/04/xmlenc#rsa-oaep-mgf1p"
	algRSAOAEP11 = "http://www.w3.org/2009/xmlenc11#rsa-oaep"
	typeElement  = "http://www.w3.org/2001/04/xmlenc#Element"
)

var errDecrypt = errors.New("the encrypted assertion could not be decrypted")

// blockAlgs are the content encryptions and their key lengths.
var blockAlgs = map[string]int{
	algAES128CBC: 16, algAES192CBC: 24, algAES256CBC: 32,
	algAES128GCM: 16, algAES192GCM: 24, algAES256GCM: 32,
}

var digestAlgs = map[string]bool{
	algSHA1: true, algSHA256: true,
	"http://www.w3.org/2001/04/xmldsig-more#sha384": true, "http://www.w3.org/2001/04/xmlenc#sha512": true,
}

var mgfAlgs = map[string]bool{
	nsXENC11 + "mgf1sha1": true, nsXENC11 + "mgf1sha224": true, nsXENC11 + "mgf1sha256": true,
	nsXENC11 + "mgf1sha384": true, nsXENC11 + "mgf1sha512": true,
}

// decrypt returns the plaintext of EncryptedAssertion ea: the assertion's XML.
func (sp *SP) decrypt(ea *etree.Element, now time.Time) ([]byte, error) {
	if err := vetEncrypted(ea); err != nil {
		return nil, err
	}
	enc, err := unmarshalEncrypted(ea)
	if err != nil {
		return nil, err
	}
	ek, err := vetDecoded(enc)
	if err != nil {
		return nil, err
	}
	if sp.Key == nil || sp.Cert == nil {
		return nil, errDecrypt
	}
	// gosaml2's ValidateEncryptionCert. A setting, not the input: named.
	if now.Before(sp.Cert.NotBefore) || now.After(sp.Cert.NotAfter) {
		return nil, fmt.Errorf("the service provider certificate (spCertificate) is valid from %s to %s, not now: encrypted assertions cannot be decrypted",
			sp.Cert.NotBefore.UTC().Format(time.RFC3339), sp.Cert.NotAfter.UTC().Format(time.RFC3339))
	}
	// The content key must have the algorithm's length, which gosaml2 does
	// not check. It unwraps with SHA-1 for the digest and MGF1 alike (any
	// other digest it fails on), so the same unwrap here gives its key.
	if d := ek.EncryptionMethod.DigestMethod; d != nil && d.Algorithm != "" && d.Algorithm != algSHA1 {
		return nil, errDecrypt
	}
	wrapped, err := base64.StdEncoding.DecodeString(ek.CipherValue)
	if err != nil {
		return nil, errDecrypt
	}
	cek, err := rsa.DecryptOAEP(sha1.New(), nil, sp.Key, wrapped, nil)
	if err != nil || len(cek) != blockAlgs[enc.EncryptionMethod.Algorithm] {
		return nil, errDecrypt
	}
	plain, err := enc.DecryptBytes(&tls.Certificate{Certificate: [][]byte{sp.Cert.Raw}, PrivateKey: sp.Key})
	if err != nil || len(plain) > MaxSize {
		return nil, errDecrypt
	}
	return plain, nil
}

// unmarshalEncrypted reads ea the way gosaml2 does.
func unmarshalEncrypted(ea *etree.Element) (*types.EncryptedAssertion, error) {
	ns, err := etreeutils.NSBuildParentContext(ea)
	if err != nil {
		return nil, err
	}
	det, err := etreeutils.NSDetatch(ns, ea)
	if err != nil {
		return nil, err
	}
	doc := etree.NewDocument()
	doc.SetRoot(det)
	b, err := doc.WriteToBytes()
	if err != nil {
		return nil, err
	}
	enc := &types.EncryptedAssertion{}
	if err := xml.Unmarshal(b, enc); err != nil {
		return nil, fmt.Errorf("the encrypted assertion does not parse: %w", err)
	}
	return enc, nil
}

// vetDecoded checks the algorithms gosaml2 will use and returns the key it
// will take.
func vetDecoded(enc *types.EncryptedAssertion) (*types.EncryptedKey, error) {
	if _, ok := blockAlgs[enc.EncryptionMethod.Algorithm]; !ok {
		return nil, fmt.Errorf("unsupported assertion encryption %q", enc.EncryptionMethod.Algorithm)
	}
	ek := &enc.EncryptedKey
	if ek.CipherValue == "" { // as DecryptBytes chooses
		ek = &enc.DetEncryptedKey
	}
	if alg := ek.EncryptionMethod.Algorithm; alg != algRSAOAEP && alg != algRSAOAEP11 {
		return nil, fmt.Errorf("unsupported key transport %q (only RSA-OAEP is)", alg)
	}
	if d := ek.EncryptionMethod.DigestMethod; d != nil && !digestAlgs[d.Algorithm] {
		return nil, fmt.Errorf("unsupported RSA-OAEP digest %q", d.Algorithm)
	}
	if ek.CipherValue == "" || enc.CipherValue == "" {
		return nil, errors.New("only an inline CipherValue is supported")
	}
	return ek, nil
}

// vetEncrypted checks the shape and algorithms of EncryptedAssertion ea,
// refusing any element it does not expect, in any namespace.
func vetEncrypted(ea *etree.Element) error {
	kids, err := expect(ea, map[string]int{nsXENC + " EncryptedData": 1, nsXENC + " EncryptedKey": -1})
	if err != nil {
		return err
	}
	ed := kids[nsXENC+" EncryptedData"][0]
	if t, ok := attr(ed, "Type"); ok && t != typeElement {
		return fmt.Errorf("unsupported EncryptedData type %q", t)
	}
	edk, err := expect(ed, map[string]int{nsXENC + " EncryptionMethod": 1, nsDS + " KeyInfo": -1, nsXENC + " CipherData": 1})
	if err != nil {
		return err
	}
	em := edk[nsXENC+" EncryptionMethod"][0]
	if alg, _ := attr(em, "Algorithm"); blockAlgs[alg] == 0 {
		return fmt.Errorf("unsupported assertion encryption %q", alg)
	}
	if _, err := expect(em, map[string]int{nsXENC + " KeySize": -1}); err != nil {
		return err
	}
	// The content key: in EncryptedData's KeyInfo, or beside EncryptedData;
	// exactly one.
	eks := kids[nsXENC+" EncryptedKey"]
	for _, ki := range edk[nsDS+" KeyInfo"] {
		k, err := expect(ki, map[string]int{nsXENC + " EncryptedKey": -1, nsDS + " RetrievalMethod": -1, nsDS + " KeyName": -1})
		if err != nil {
			return err
		}
		eks = append(eks, k[nsXENC+" EncryptedKey"]...)
	}
	if len(eks) != 1 {
		return errors.New("the encrypted assertion must carry exactly one EncryptedKey")
	}
	ekk, err := expect(eks[0], map[string]int{nsXENC + " EncryptionMethod": 1, nsDS + " KeyInfo": -1, nsXENC + " CipherData": 1,
		nsXENC + " ReferenceList": -1, nsXENC + " CarriedKeyName": -1})
	if err != nil {
		return err
	}
	if err := vetKeyTransport(ekk[nsXENC+" EncryptionMethod"][0]); err != nil {
		return err
	}
	for _, cd := range []*etree.Element{ekk[nsXENC+" CipherData"][0], edk[nsXENC+" CipherData"][0]} {
		c, err := expect(cd, map[string]int{nsXENC + " CipherValue": 1})
		if err != nil {
			return errors.New("only an inline CipherValue is supported")
		}
		if v := c[nsXENC+" CipherValue"][0]; len(v.ChildElements()) > 0 || strings.TrimSpace(content(v)) == "" {
			return errors.New("only an inline CipherValue is supported")
		}
	}
	return nil
}

// expect returns e's child elements by "namespace local", refusing any not
// in want and more than one of a kind; want[k] is 1 for exactly one, -1 for
// at most one.
func expect(e *etree.Element, want map[string]int) (map[string][]*etree.Element, error) {
	kids, err := elements(e)
	if err != nil {
		return nil, err
	}
	out := map[string][]*etree.Element{}
	for _, k := range kids {
		key := k.NamespaceURI() + " " + k.Tag
		if _, ok := want[key]; !ok {
			return nil, fmt.Errorf("unsupported <%s> in <%s>", k.FullTag(), e.Tag)
		}
		if out[key] = append(out[key], k); len(out[key]) > 1 {
			return nil, fmt.Errorf("more than one <%s> in <%s>", k.Tag, e.Tag)
		}
	}
	for key, n := range want {
		if n == 1 && len(out[key]) != 1 {
			return nil, fmt.Errorf("<%s> lacks a <%s>", e.Tag, strings.SplitN(key, " ", 2)[1])
		}
	}
	return out, nil
}

// vetKeyTransport checks an EncryptedKey's method: RSA-OAEP only.
func vetKeyTransport(em *etree.Element) error {
	alg, _ := attr(em, "Algorithm")
	if alg != algRSAOAEP && alg != algRSAOAEP11 {
		return fmt.Errorf("unsupported key transport %q (only RSA-OAEP is)", alg)
	}
	kids, err := elements(em)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, k := range kids {
		a, _ := attr(k, "Algorithm")
		switch {
		case is(k, nsDS, "DigestMethod") && !seen["d"]:
			seen["d"] = true
			if !digestAlgs[a] {
				return fmt.Errorf("unsupported RSA-OAEP digest %q", a)
			}
		case is(k, nsXENC11, "MGF") && alg == algRSAOAEP11 && !seen["m"]:
			seen["m"] = true
			if !mgfAlgs[a] {
				return fmt.Errorf("unsupported RSA-OAEP mask generation %q", a)
			}
		default:
			return fmt.Errorf("unsupported <%s> in the key transport method", k.FullTag())
		}
	}
	return nil
}
