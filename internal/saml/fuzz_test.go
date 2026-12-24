package saml_test

import (
	"strings"
	"testing"
	"time"

	"commandcenter/internal/saml"
	"commandcenter/internal/saml/samltest"
)

// FuzzParseResponse sends arbitrary documents to the ACS parsing path, which
// reads attacker bytes before any signature has verified: decode64, the XML
// vetting, the ID and signature-placement checks, and the decryption of
// encrypted assertions. No input may panic, and an accepted one must come
// with its assertion. raw sends data as the posted SAMLResponse itself, so
// the base64 decoding is fuzzed too. scripts/fuzz.sh runs it.
//
// The keys are made anew in every fuzzing process, so a mutated signed seed
// verifies only in the process that made it; crashers do not depend on it.
func FuzzParseResponse(f *testing.F) {
	idp := samltest.New(f)
	md, err := saml.ParseMetadata([]byte(idp.Metadata()))
	if err != nil {
		f.Fatal(err)
	}
	sp := &saml.SP{EntityID: entityID, ACSURL: acs, IdP: md, ValidateResponseSignature: true,
		ValidateAssertionSignature: true, ClockSkew: 2 * time.Minute}
	keyPEM, certPEM, err := saml.GenerateKeyPair("cc.example")
	if err != nil {
		f.Fatal(err)
	}
	if sp.Key, sp.Cert, err = saml.ParseKeyPair(keyPEM, certPEM); err != nil {
		f.Fatal(err)
	}

	p := idp.Defaults(entityID, acs, reqID, now)
	signedA := idp.Sign(f, samltest.Assertion(p), p.AssertionID, samltest.SignOpts{})
	signed := idp.Sign(f, samltest.Response(p, signedA), p.ResponseID, samltest.SignOpts{})
	encrypted := samltest.Response(p, samltest.Encrypt(f, signedA, sp.Cert, samltest.AES256GCM, false))
	evilP := p
	evilP.AssertionID, evilP.NameID = "_evil", "admin"
	wrapped := samltest.Response(p, strings.Replace(samltest.Assertion(evilP), "<saml:Conditions",
		"<saml:Advice>"+signedA+"</saml:Advice><saml:Conditions", 1))
	// The valid seeds must pass, or the fuzzer starts from refusals only.
	for name, doc := range map[string]string{"signed": signed, "encrypted": encrypted} {
		if _, err := sp.ParseResponse(samltest.Encode(doc), reqID, now); err != nil {
			f.Fatalf("seed %s refused: %v", name, err)
		}
	}
	for _, doc := range []string{signed, encrypted, wrapped, samltest.Response(p, samltest.Assertion(p))} {
		f.Add([]byte(doc), false)
	}
	f.Add([]byte(samltest.Encode(signed)), true)
	f.Add([]byte("PHg+"), true)
	f.Add([]byte(""), false)

	f.Fuzz(func(t *testing.T, data []byte, raw bool) {
		encoded := string(data)
		if !raw {
			encoded = samltest.Encode(encoded)
		}
		start := time.Now()
		a, err := sp.ParseResponse(encoded, reqID, now)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("one input took %v", d)
		}
		if err == nil && a == nil {
			t.Fatal("accepted without an assertion")
		}
	})
}
