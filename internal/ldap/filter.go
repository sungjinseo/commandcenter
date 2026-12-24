package ldap

import (
	"errors"
	"fmt"
	"strings"

	ber "github.com/go-asn1-ber/asn1-ber"
	goldap "github.com/go-ldap/ldap/v3"

	"commandcenter/internal/meta"
)

// maxFilterDepth bounds the nesting of a filter.
const maxFilterDepth = 16

// EscapeFilter escapes s for use as an assertion value in a search filter
// (RFC 4515 3): '\', '*', '(', ')', NUL and every byte over 0x7f become \XX
// (go-ldap's EscapeFilter).
func EscapeFilter(s string) string { return goldap.EscapeFilter(s) }

// UserFilter substitutes the escaped user name for every {user} in filter.
func UserFilter(filter, user string) string {
	return strings.ReplaceAll(filter, "{user}", EscapeFilter(user))
}

// GroupFilter finds the static groups of a user: the named entries of the
// group class whose member attribute holds the member format, filled in with
// the user's id and DN in one pass (a name holding "${dn}" stays that name).
// The whole value is escaped once: with it, no name or DN changes the filter,
// and a search that hands out roles cannot be widened. A user id that could
// also change the DN of a format like uid=${username},ou=people does not sign
// in (meta.ValidUserID).
func GroupFilter(cfg meta.LDAP, id, dn string) string {
	member := strings.NewReplacer("${username}", id, "${dn}", dn).Replace(cfg.GroupMemberFormat)
	return "(&(objectClass=" + EscapeFilter(cfg.GroupObjectClass) + ")(" + cfg.GroupIDAttr + "=*)(" +
		cfg.GroupMemberAttr + "=" + EscapeFilter(member) + "))"
}

// CheckFilter reports whether s is a search filter this client sends. go-ldap
// compiles it (RFC 4515); of what it accepts only '&', '|' (each with at least
// one part), '!', equality and presence ("attr=*") pass, nested no deeper than
// maxFilterDepth, with attribute names of letters, digits, '-', '.' and ';'.
// Substring, ordering, approximate and extensible matches are refused, and so
// is a '(' that opens no filter, such as one inside a value: it must be
// written \28.
func CheckFilter(s string) error {
	for i := 0; i < len(s); i++ {
		if s[i] == '(' && !opensFilter(s, i) {
			return fmt.Errorf("ldap filter: unescaped '(' at offset %d", i)
		}
	}
	p, err := goldap.CompileFilter(s)
	if err != nil {
		var le *goldap.Error
		if errors.As(err, &le) && le.Err != nil {
			err = le.Err
		}
		return fmt.Errorf("ldap filter: %s", strings.TrimPrefix(err.Error(), "ldap: "))
	}
	return checkFilter(p, 0)
}

// opensFilter reports whether the '(' at s[i] starts a filter: the first, one
// after a whole filter, or the first of an and, or or not. A '(' anywhere else
// is in a value, as the decoder would read it.
func opensFilter(s string, i int) bool {
	switch {
	case i == 0 || s[i-1] == ')':
		return true
	case i >= 2 && s[i-2] == '(' && strings.IndexByte("&|!", s[i-1]) >= 0:
		return opensFilter(s, i-2)
	}
	return false
}

func checkFilter(p *ber.Packet, depth int) error {
	if depth > maxFilterDepth {
		return fmt.Errorf("ldap filter: nested deeper than %d", maxFilterDepth)
	}
	if p.ClassType != ber.ClassContext {
		return errors.New("ldap filter: not a filter")
	}
	switch p.Tag {
	case goldap.FilterAnd, goldap.FilterOr:
		if len(p.Children) == 0 {
			return errors.New("ldap filter: empty filter list")
		}
		for _, c := range p.Children {
			if err := checkFilter(c, depth+1); err != nil {
				return err
			}
		}
		return nil
	case goldap.FilterNot:
		if len(p.Children) != 1 {
			return errors.New("ldap filter: '!' takes one filter")
		}
		return checkFilter(p.Children[0], depth+1)
	case goldap.FilterEqualityMatch:
		if len(p.Children) != 2 {
			return errors.New("ldap filter: malformed equality match")
		}
		return checkAttr(p.Children[0].Data.String())
	case goldap.FilterPresent:
		return checkAttr(p.Data.String())
	case goldap.FilterSubstrings:
		return errors.New("ldap filter: substring matches are not supported")
	}
	return errors.New("ldap filter: only '=' matches are supported")
}

func checkAttr(a string) error {
	if a == "" {
		return errors.New("ldap filter: expected an attribute")
	}
	for i := 0; i < len(a); i++ {
		if c := a[i]; !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == ';') {
			return fmt.Errorf("ldap filter: invalid attribute %.64q", a)
		}
	}
	return nil
}
