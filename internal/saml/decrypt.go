package saml

import (
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"time"

	"github.com/beevik/etree"
	"github.com/russellhaering/gosaml2/types"
	"github.com/russellhaering/goxmldsig/etreeutils"
)

// An EncryptedAssertion (XML Encryption 1.1) is decrypted by gosaml2 with
// the service provider's key: the content key transported with RSA-OAEP,
// the assertion encrypted with AES-GCM or AES-CBC. Before that, vetEncrypted
// refuses what this package never accepted and gosaml2 would: RSA PKCS#1
// v1.5 key transport (Bleichenbacher), Triple DES, more than one key. Every
// failure past those checks is the same error, so the answers are no
// oracle.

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

var blockAlgs = map[string]bool{
	algAES128CBC: true, algAES192CBC: true, algAES256CBC: true,
	algAES128GCM: true, algAES192GCM: true, algAES256GCM: true,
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
	// The key and certificate must be there and the certificate valid now
	// (gosaml2's ValidateEncryptionCert).
	if sp.Key == nil || sp.Cert == nil || now.Before(sp.Cert.NotBefore) || now.After(sp.Cert.NotAfter) {
		return nil, errDecrypt
	}
	ns, err := etreeutils.NSBuildParentContext(ea)
	if err != nil {
		return nil, errDecrypt
	}
	det, err := etreeutils.NSDetatch(ns, ea)
	if err != nil {
		return nil, errDecrypt
	}
	doc := etree.NewDocument()
	doc.SetRoot(det)
	b, err := doc.WriteToBytes()
	if err != nil {
		return nil, errDecrypt
	}
	var enc types.EncryptedAssertion
	if err := xml.Unmarshal(b, &enc); err != nil {
		return nil, errDecrypt
	}
	plain, err := enc.DecryptBytes(&tls.Certificate{Certificate: [][]byte{sp.Cert.Raw}, PrivateKey: sp.Key})
	if err != nil || len(plain) > MaxSize {
		return nil, errDecrypt
	}
	return plain, nil
}

// vetEncrypted checks the algorithms and shape of EncryptedAssertion ea.
func vetEncrypted(ea *etree.Element) error {
	ed, err := child(ea, nsXENC, "EncryptedData")
	if err != nil {
		return err
	}
	if t, ok := attr(ed, "Type"); ok && t != typeElement {
		return fmt.Errorf("unsupported EncryptedData type %q", t)
	}
	em, err := child(ed, nsXENC, "EncryptionMethod")
	if err != nil {
		return err
	}
	if alg, _ := attr(em, "Algorithm"); !blockAlgs[alg] {
		return fmt.Errorf("unsupported assertion encryption %q", alg)
	}
	// The content key: in EncryptedData's KeyInfo, or beside EncryptedData.
	var eks []*etree.Element
	for _, ki := range children(ed, nsDS, "KeyInfo") {
		eks = append(eks, children(ki, nsXENC, "EncryptedKey")...)
	}
	if len(eks) == 0 {
		eks = children(ea, nsXENC, "EncryptedKey")
	}
	if len(eks) != 1 {
		return errors.New("the encrypted assertion must carry exactly one EncryptedKey")
	}
	if err := vetKeyTransport(eks[0]); err != nil {
		return err
	}
	for _, n := range []*etree.Element{eks[0], ed} {
		cd, err := child(n, nsXENC, "CipherData")
		if err != nil {
			return err
		}
		if _, err := child(cd, nsXENC, "CipherValue"); err != nil {
			return errors.New("only an inline CipherValue is supported")
		}
	}
	return nil
}

// vetKeyTransport checks an EncryptedKey's method: RSA-OAEP only.
func vetKeyTransport(ek *etree.Element) error {
	em, err := child(ek, nsXENC, "EncryptionMethod")
	if err != nil {
		return err
	}
	alg, _ := attr(em, "Algorithm")
	if alg != algRSAOAEP && alg != algRSAOAEP11 {
		return fmt.Errorf("unsupported key transport %q (only RSA-OAEP is)", alg)
	}
	kids, err := elements(em)
	if err != nil {
		return err
	}
	for _, k := range kids {
		a, _ := attr(k, "Algorithm")
		switch {
		case is(k, nsDS, "DigestMethod"):
			if !digestAlgs[a] {
				return fmt.Errorf("unsupported RSA-OAEP digest %q", a)
			}
		case is(k, nsXENC11, "MGF") && alg == algRSAOAEP11:
			if !mgfAlgs[a] {
				return fmt.Errorf("unsupported RSA-OAEP mask generation %q", a)
			}
		default:
			return fmt.Errorf("unsupported <%s> in the key transport method", k.Tag)
		}
	}
	return nil
}
