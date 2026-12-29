package upstream

import (
	"context"
	"crypto/sha256"
	"fmt"
	"html"
	"net/url"
	pathpkg "path"
	"regexp"
	"strings"
)

var (
	sepRE     = regexp.MustCompile(`[-_.]+`)
	versionRE = regexp.MustCompile(`-[vV]?[0-9]`)
	hrefRE    = regexp.MustCompile(`(?i)\shref\s*=\s*(?:"([^"]*)"|'([^']*)')`)

	versionMetaRE = regexp.MustCompile(`(?i)<meta\s[^>]*name\s*=\s*["']pypi:repository-version["']`)
)

// normalize is the PEP 503 form of a project name, as pypi.Normalize
// (internal/format/pypi/name.go).
func normalize(name string) string { return strings.ToLower(sepRE.ReplaceAllString(name, "-")) }

// project returns the normalized project of the distribution file at path, ""
// if its name has none. The hosted layout is "packages/<project>/<file>"
// (fileKey in internal/format/pypi/name.go). The directory is taken when the
// file name starts with it, as a project name can itself hold a dash and a
// digit ("python-2to3"); otherwise the name ends at the first dash a version
// follows, as sdistSplit there.
func project(path string) string {
	file := pathpkg.Base(path)
	if dir := pathpkg.Base(pathpkg.Dir(path)); dir != "." {
		if p := normalize(dir); strings.HasPrefix(normalize(file), p+"-") {
			return p
		}
	}
	if m := versionRE.FindStringIndex(file); m != nil {
		return normalize(file[:m[0]])
	}
	return ""
}

// pypi returns the #sha256= of the link to the file of path on the project's
// PEP 503 page.
func pypi(ctx context.Context, get Getter, base, path string) (Checksums, error) {
	name, file := project(path), pathpkg.Base(path)
	if name == "" {
		return Checksums{}, ErrNotUpstream
	}
	b, err := fetch(ctx, get, base+"simple/"+url.PathEscape(name)+"/", maxBody)
	if err != nil {
		return Checksums{}, err
	}
	// Only a simple page says that a file is not there: it declares its version
	// (PEP 629) or links a file of the project. Anything else answered with 200,
	// such as a block or maintenance page, says nothing.
	simple := versionMetaRE.Match(b)
	for _, m := range hrefRE.FindAllStringSubmatch(string(b), -1) {
		u, err := url.Parse(html.UnescapeString(m[1] + m[2]))
		if err != nil {
			continue
		}
		linked := pathpkg.Base(u.Path)
		if linked != file {
			simple = simple || strings.HasPrefix(normalize(linked), name+"-")
			continue
		}
		if v, ok := strings.CutPrefix(u.Fragment, "sha256="); ok {
			if sum := digest(v, sha256.Size); sum != "" {
				return Checksums{SHA256: sum}, nil
			}
		}
		return Checksums{}, fmt.Errorf("%w: no SHA-256 of %s", ErrUnavailable, file)
	}
	if !simple {
		return Checksums{}, fmt.Errorf("%w: the answer is not the simple page of %s", ErrUnavailable, name)
	}
	return Checksums{}, ErrNotUpstream
}
