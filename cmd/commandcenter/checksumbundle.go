package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"commandcenter/internal/component"
	"commandcenter/internal/format/maven"
	"commandcenter/internal/format/npm"
	"commandcenter/internal/format/pypi"
	"commandcenter/internal/upstream"
	"commandcenter/internal/vuln"
)

const bundleUsage = "usage: commandcenter checksum-bundle -format maven|npm|pypi -dir DIR -out FILE [-remote URL] [-gzip] " +
	"(run it where the official repository is reachable, then import the bundle on the server)"

var officialRemotes = map[string]string{
	"maven": "https://repo1.maven.org/maven2",
	"npm":   "https://registry.npmjs.org",
	"pypi":  "https://pypi.org",
}

// lookupTimeout bounds one upstream.Lookup, as the server does.
const lookupTimeout = 15 * time.Second

// bundleStderr is where the reasons of left-out files go; tests replace it.
var bundleStderr io.Writer = os.Stderr

// checksumBundle writes the official checksums of the files of a folder as a
// bundle for a server without access to the official repository. Only a file
// that equals the official one is put into the bundle; every other one is
// printed, and any of them is an error.
func checksumBundle(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("checksum-bundle", flag.ContinueOnError)
	format := flags.String("format", "", "maven, npm or pypi (required)")
	dir := flags.String("dir", "", "folder of the files (required)")
	out := flags.String("out", "", "bundle file to write (required)")
	remote := flags.String("remote", "", "official repository or a mirror of it (default: the format's official one)")
	compress := flags.Bool("gzip", false, "gzip the bundle")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if officialRemotes[*format] == "" || *dir == "" || *out == "" || flags.NArg() > 0 {
		return errors.New(bundleUsage)
	}
	if *remote == "" {
		*remote = officialRemotes[*format]
	}
	base, err := url.Parse(*remote)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return errors.New("-remote must be an http or https URL") // not echoed: it may hold a password
	}
	shown := *base
	shown.User = nil

	files, skipped, err := bundleFiles(*format, *dir, *out)
	if err != nil {
		return err
	}
	get := func(ctx context.Context, target string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "commandcenter/"+version)
		if base.User != nil && req.URL.Host == base.Host {
			password, _ := base.User.Password()
			req.SetBasicAuth(base.User.Username(), password)
		}
		return http.DefaultClient.Do(req) // the proxy comes from the environment
	}

	root := os.DirFS(*dir)
	var entries []upstream.BundleEntry
	seen := map[upstream.BundleEntry]bool{}
	for _, file := range skipped {
		fmt.Fprintln(stdout, "skipped", file)
	}
	left := len(skipped)
	placed := map[string]string{} // file to its path in the repository
	for _, file := range files {
		// Without credentials, so that no error names them.
		e, problem, reason, err := bundleEntry(get, *format, shown.String(), root, file, placed)
		if reason != nil {
			fmt.Fprintf(bundleStderr, "%s: %v\n", file, reason)
		}
		switch {
		case err != nil:
			return err
		case problem != "":
			left++
			fmt.Fprintln(stdout, problem, file)
		case !seen[e]: // the same file may lie twice in the folder
			seen[e] = true
			entries = append(entries, e)
		}
	}

	h := upstream.BundleHeader{Created: time.Now().UTC(), Remote: shown.String(), Tool: "commandcenter " + version}
	sum, err := writeBundleFile(*out, *compress, h, entries)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "bundle %s sha256 %s, %d files\n", *out, sum, len(entries))
	if left > 0 {
		return fmt.Errorf("%d files are not in the bundle", left)
	}
	return nil
}

// bundleFiles returns the files of dir, as slash-separated paths, that the
// bundle must account for: all but hidden ones, the checksums and metadata a
// repository makes itself, and out. skipped holds what is not read at all:
// links, to files or folders, and other things than regular files.
func bundleFiles(format, dir, out string) (files, skipped []string, err error) {
	outInfo, _ := os.Stat(out) // nil if there is none yet
	err = fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if p != "." && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info() // of a link itself
		if err != nil {
			return err
		}
		switch {
		case outInfo != nil && os.SameFile(info, outInfo):
		case ignoredFile(format, name):
		case !info.Mode().IsRegular():
			skipped = append(skipped, p)
		default:
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", dir, err)
	}
	return files, skipped, nil
}

// ignoredFile reports whether name is no package file: what the server does
// not judge, and what a local Maven repository keeps beside the artifacts.
func ignoredFile(format, name string) bool {
	switch pathpkg.Ext(name) {
	case ".sha1", ".md5", ".sha256", ".sha512":
		return true
	}
	switch format {
	case "maven":
		return strings.HasPrefix(name, "maven-metadata") || name == "_remote.repositories" ||
			name == "_maven.repositories" || name == "resolver-status.properties" || strings.HasSuffix(name, ".lastUpdated")
	case "pypi":
		return strings.HasSuffix(name, ".asc") || strings.HasSuffix(name, ".metadata")
	}
	return false
}

// bundleEntry compares one file with the official one. problem is "" and e
// its entry when they are equal, else the word the file is reported with, and
// reason, if there is more to say. err is that of a file that cannot be read.
// placed collects the paths of the files, for the signatures that follow them.
func bundleEntry(get upstream.Getter, format, remote string, root fs.FS, file string,
	placed map[string]string) (e upstream.BundleEntry, problem string, reason, err error) {
	f, err := root.Open(file)
	if err != nil {
		return e, "", nil, err
	}
	defer f.Close()
	h1, h256, h512 := sha1.New(), sha256.New(), sha512.New()
	if _, err := io.Copy(io.MultiWriter(h1, h256, h512), f); err != nil {
		return e, "", nil, fmt.Errorf("read %s: %w", file, err)
	}
	sums := [3]string{hex.EncodeToString(h1.Sum(nil)), hex.EncodeToString(h256.Sum(nil)), hex.EncodeToString(h512.Sum(nil))}

	path, ok := hostedPath(format, root, file)
	// A maven signature goes where its file went; a file sorts before it.
	if signed, isSig := strings.CutSuffix(file, ".asc"); isSig && format == "maven" && placed[signed] != "" {
		path, ok = placed[signed]+".asc", true
	}
	// A file whose place in a repository cannot be told is not in the official
	// one; nor is one the server would refuse to import (upstream.ReadBundle).
	if !ok || !fs.ValidPath(path) || strings.ContainsAny(path, "\\\x00") || len(path) > 4096 {
		return e, "not-upstream", errors.New("cannot place this file in a " + format + " repository"), nil
	}
	placed[file] = path
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	official, err := upstream.Lookup(ctx, get, format, remote, path)
	switch {
	case errors.Is(err, upstream.ErrNotUpstream):
		return e, "not-upstream", nil, nil
	case err != nil:
		return e, "unavailable", err, nil
	case !official.Matches(sums[0], sums[1], sums[2]):
		return e, "mismatch", nil, nil
	}
	e = upstream.BundleEntry{Format: format, Path: path, SHA1: sums[0], SHA256: sums[1], SHA512: sums[2]}
	// The names the server gives the file.
	if group, name, ver, ok := component.DeriveAsset(format, path); ok {
		if p, ok := vuln.FromComponent(format, group, name, ver); ok {
			e.Coordinate, e.Version = p.Name, p.Version
		}
	}
	return e, "", nil, nil
}

// hostedPath returns the path file has in a hosted repository of format.
func hostedPath(format string, root fs.FS, file string) (string, bool) {
	switch format {
	case "maven":
		return mavenPath(root, file)
	case "npm":
		return npmPath(root, file)
	}
	return pypiPath(pathpkg.Base(file))
}

// npmPath is npm.TarballKey of the name and version in the tarball's
// package.json, as a publish stores it.
func npmPath(root fs.FS, file string) (string, bool) {
	f, err := root.Open(file)
	if err != nil {
		return "", false
	}
	defer f.Close()
	name, ver, err := npm.TarballPackage(context.Background(), f)
	if err != nil || name == "" || ver == "" {
		return "", false
	}
	return npm.TarballKey(name, npm.TarballFile(name, ver)), true
}

// pypiPath is "packages/<project>/<file>". A wheel names its project before
// the first dash. In an sdist name the project ends at the first dash that
// leaves a valid version, as "python-2to3-1.0" holds more than one dash.
func pypiPath(file string) (string, bool) {
	for i := 1; i < len(file); i++ {
		if file[i] != '-' {
			continue
		}
		name := file[:i]
		ver := file[i+1:]
		if strings.HasSuffix(strings.ToLower(file), ".whl") {
			ver, _, _ = strings.Cut(ver, "-")
		} else {
			for _, ext := range []string{".tar.gz", ".zip"} {
				if n := len(ver) - len(ext); n > 0 && strings.EqualFold(ver[n:], ext) {
					ver = ver[:n]
				}
			}
		}
		if pypi.CheckUpload(name, ver, file) == nil {
			return "packages/" + pypi.Normalize(name) + "/" + file, true
		}
	}
	return "", false
}

type gav struct{ group, artifact, version string }

// prefixOf reports whether file is named as an artifact of g.
func (g gav) prefixOf(file string) bool {
	rest, ok := strings.CutPrefix(file, g.artifact+"-"+g.version)
	return ok && rest != "" && (rest[0] == '.' || rest[0] == '-')
}

// path is the layout path of file as an artifact of g. A file that is not
// named <artifactId>-<version> takes that name, with its extension.
func (g gav) path(file string) string {
	if !g.prefixOf(file) {
		file = g.artifact + "-" + g.version + pathpkg.Ext(file)
	}
	return strings.ReplaceAll(g.group, ".", "/") + "/" + g.artifact + "/" + g.version + "/" + file
}

// mavenPath is file itself when it lies in the repository layout. Else its
// coordinates are read, in this order, from the pom of the same name beside
// it (or itself), from its pom.properties, or from a pom beside it whose name
// its name starts with (a sources or other classifier jar).
func mavenPath(root fs.FS, file string) (string, bool) {
	if p, err := maven.ParsePath(file); err == nil && p.Coords != nil {
		return file, true
	}
	name, ext := pathpkg.Base(file), pathpkg.Ext(file)
	if ext == ".pom" {
		g, ok := pomGAV(root, file)
		return g.path(name), ok
	}
	if g, ok := pomGAV(root, strings.TrimSuffix(file, ext)+".pom"); ok {
		return g.path(name), true
	}
	props := jarGAVs(root, file)
	// The longest name first: a shaded jar holds those of its dependencies too.
	slices.SortStableFunc(props, func(a, b gav) int { return len(b.artifact) - len(a.artifact) })
	for _, g := range props {
		if g.prefixOf(name) {
			return g.path(name), true
		}
	}
	// The pom of "a-1.0-sources.jar" is "a-1.0.pom": a shorter part of the name.
	for i := len(name) - 1; i > 0; i-- {
		if name[i] != '-' && name[i] != '.' {
			continue
		}
		if g, ok := pomGAV(root, pathpkg.Join(pathpkg.Dir(file), name[:i]+".pom")); ok && g.prefixOf(name) {
			return g.path(name), true
		}
	}
	if len(props) == 1 { // a renamed jar
		return props[0].path(name), true
	}
	return "", false
}

func pomGAV(root fs.FS, file string) (gav, bool) {
	if info, err := fs.Lstat(root, file); err != nil || !info.Mode().IsRegular() { // no link is followed
		return gav{}, false
	}
	f, err := root.Open(file)
	if err != nil {
		return gav{}, false
	}
	defer f.Close()
	g, a, v, err := maven.POMCoordinates(context.Background(), f)
	return gav{g, a, v}, err == nil
}

// maxPomProperties bounds one pom.properties read from a jar.
const maxPomProperties = 64 << 10

// jarGAVs returns the coordinates in the jar's META-INF/maven/**/pom.properties,
// none if file is no zip archive.
func jarGAVs(root fs.FS, file string) []gav {
	f, err := root.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	r, ok := f.(io.ReaderAt)
	if err != nil || !ok {
		return nil
	}
	zr, err := zip.NewReader(r, info.Size())
	if err != nil {
		return nil
	}
	var out []gav
	for _, zf := range zr.File {
		if !strings.HasPrefix(zf.Name, "META-INF/maven/") || pathpkg.Base(zf.Name) != "pom.properties" {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			continue
		}
		props := map[string]string{}
		lines := bufio.NewScanner(io.LimitReader(rc, maxPomProperties))
		for lines.Scan() {
			if k, v, ok := strings.Cut(lines.Text(), "="); ok {
				props[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		rc.Close()
		if g := (gav{props["groupId"], props["artifactId"], props["version"]}); g.group != "" && g.artifact != "" && g.version != "" {
			out = append(out, g)
		}
	}
	return out
}

// writeBundleFile writes the bundle to out, replacing it only when it is
// complete, and returns the sha256 of the file.
func writeBundleFile(out string, compress bool, h upstream.BundleHeader, entries []upstream.BundleEntry) (string, error) {
	var buf bytes.Buffer
	var w io.Writer = &buf
	var zw *gzip.Writer
	if compress {
		zw = gzip.NewWriter(&buf)
		w = zw
	}
	if err := upstream.WriteBundle(w, h, entries); err != nil {
		return "", err
	}
	if zw != nil {
		if err := zw.Close(); err != nil {
			return "", err
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(out), ".ccsum-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) // gone already after the rename
	_, err = tmp.Write(buf.Bytes())
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), out); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), nil
}
