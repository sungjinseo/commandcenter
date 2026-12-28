package saml

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/beevik/etree"
)

// SAML documents are read with etree, the tree goxmldsig verifies. Before
// that, vetXML refuses what the tree would quietly accept: a DTD, a second
// root, tags that do not match, undeclared prefixes, duplicate attributes,
// deep nesting. It only reads encoding/xml's tokens; nothing is taken from
// it.

// Namespaces.
const (
	nsXML    = "http://www.w3.org/XML/1998/namespace"
	nsP      = "urn:oasis:names:tc:SAML:2.0:protocol"
	nsA      = "urn:oasis:names:tc:SAML:2.0:assertion"
	nsMD     = "urn:oasis:names:tc:SAML:2.0:metadata"
	nsDS     = "http://www.w3.org/2000/09/xmldsig#"
	nsXENC   = "http://www.w3.org/2001/04/xmlenc#"
	nsXENC11 = "http://www.w3.org/2009/xmlenc11#"
	nsEC     = "http://www.w3.org/2001/10/xml-exc-c14n#"
)

// maxDepth bounds element nesting; SAML documents are a dozen deep.
const maxDepth = 64

var errDTD = errors.New("the XML has a DTD, which is not allowed")

// readXML vets b, one UTF-8 XML document, and returns its root element.
// scope holds the prefixes declared around the document (those around a
// decrypted assertion); nil for none.
func readXML(b []byte, scope []string) (*etree.Element, error) {
	if err := vetXML(b, scope); err != nil {
		return nil, err
	}
	doc := etree.NewDocument()
	doc.ReadSettings.MaxDepth = maxDepth
	if err := doc.ReadFromBytes(b); err != nil {
		return nil, fmt.Errorf("the XML does not parse: %w", err)
	}
	root := doc.Root()
	if root == nil {
		return nil, errors.New("the XML does not parse: no root element")
	}
	return root, nil
}

func vetXML(b []byte, scope []string) error {
	d := xml.NewDecoder(bytes.NewReader(b))
	outer := map[string]bool{"xml": true}
	for _, p := range scope {
		outer[p] = true
	}
	stack := []map[string]bool{outer}
	var names []xml.Name
	declared := func(p string) bool {
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i][p] {
				return true
			}
		}
		return false
	}
	roots := 0
	for first := true; ; first = false {
		tok, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("the XML does not parse: %w", err)
		}
		switch t := tok.(type) {
		case xml.ProcInst:
			if strings.EqualFold(t.Target, "xml") && !first {
				return errors.New("the XML does not parse: misplaced XML declaration")
			}
		case xml.Directive:
			return errDTD
		case xml.CharData:
			if len(names) == 0 && strings.Trim(string(t), " \t\r\n") != "" {
				return errors.New("the XML does not parse: text outside the root element")
			}
		case xml.StartElement:
			if len(names) == 0 {
				if roots++; roots > 1 {
					return errors.New("the XML does not parse: more than one root element")
				}
			}
			if len(names) >= maxDepth {
				return errors.New("the XML nests too deeply")
			}
			decl := map[string]bool{}
			for _, a := range t.Attr {
				switch {
				case a.Name.Space == "xmlns":
					if a.Value == "" || a.Name.Local == "xmlns" || (a.Name.Local == "xml") != (a.Value == nsXML) {
						return fmt.Errorf("the XML does not parse: bad namespace declaration of %q", a.Name.Local)
					}
					if decl[a.Name.Local] {
						return errors.New("the XML does not parse: a namespace is declared twice")
					}
					decl[a.Name.Local] = true
				case a.Name.Space == "" && a.Name.Local == "xmlns":
					if decl[""] {
						return errors.New("the XML does not parse: a namespace is declared twice")
					}
					decl[""] = true
				}
			}
			stack = append(stack, decl)
			if t.Name.Space != "" && !declared(t.Name.Space) {
				return fmt.Errorf("the XML does not parse: undeclared prefix %q", t.Name.Space)
			}
			seen := map[xml.Name]bool{}
			for _, a := range t.Attr {
				if a.Name.Space != "" && a.Name.Space != "xmlns" && !declared(a.Name.Space) {
					return fmt.Errorf("the XML does not parse: undeclared prefix %q", a.Name.Space)
				}
				if seen[a.Name] {
					return fmt.Errorf("the XML does not parse: duplicate attribute %q", a.Name.Local)
				}
				seen[a.Name] = true
			}
			names = append(names, t.Name)
		case xml.EndElement:
			if len(names) == 0 || t.Name != names[len(names)-1] {
				return errors.New("the XML does not parse: mismatched end tag")
			}
			names, stack = names[:len(names)-1], stack[:len(stack)-1]
		}
	}
	if roots == 0 || len(names) != 0 {
		return errors.New("the XML does not parse: unexpected end")
	}
	return nil
}

// scopeOf lists the prefixes declared around and on e ("" for the default
// namespace).
func scopeOf(e *etree.Element) []string {
	var out []string
	for ; e != nil; e = e.Parent() {
		for _, a := range e.Attr {
			switch {
			case a.Space == "xmlns":
				out = append(out, a.Key)
			case a.Space == "" && a.Key == "xmlns":
				out = append(out, "")
			}
		}
	}
	return out
}

func is(e *etree.Element, space, local string) bool {
	return e != nil && e.Tag == local && e.NamespaceURI() == space
}

// attr is e's unprefixed attribute local.
func attr(e *etree.Element, local string) (string, bool) {
	for _, a := range e.Attr {
		if a.Space == "" && a.Key == local {
			return a.Value, true
		}
	}
	return "", false
}

// elements are e's child elements; text other than white space between
// them is an error.
func elements(e *etree.Element) ([]*etree.Element, error) {
	var out []*etree.Element
	for _, t := range e.Child {
		switch c := t.(type) {
		case *etree.Element:
			out = append(out, c)
		case *etree.CharData:
			if strings.Trim(c.Data, " \t\r\n") != "" {
				return nil, fmt.Errorf("unexpected text in <%s>", e.Tag)
			}
		}
	}
	return out, nil
}

func children(e *etree.Element, space, local string) []*etree.Element {
	var out []*etree.Element
	for _, c := range e.ChildElements() {
		if is(c, space, local) {
			out = append(out, c)
		}
	}
	return out
}

func child(e *etree.Element, space, local string) (*etree.Element, error) {
	c := children(e, space, local)
	if len(c) != 1 {
		return nil, fmt.Errorf("<%s> must have exactly one <%s>", e.Tag, local)
	}
	return c[0], nil
}

// content is all the text below e, comments left out.
func content(e *etree.Element) string {
	var b strings.Builder
	var walk func(*etree.Element)
	walk = func(e *etree.Element) {
		for _, t := range e.Child {
			switch c := t.(type) {
			case *etree.CharData:
				b.WriteString(c.Data)
			case *etree.Element:
				walk(c)
			}
		}
	}
	walk(e)
	return b.String()
}

// walk calls fn for e and every element below it, in document order.
func walk(e *etree.Element, fn func(*etree.Element)) {
	fn(e)
	for _, c := range e.ChildElements() {
		walk(c, fn)
	}
}

// decode64 decodes base64 that may be wrapped over lines.
func decode64(s string) ([]byte, error) {
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
	return base64.StdEncoding.DecodeString(s)
}
