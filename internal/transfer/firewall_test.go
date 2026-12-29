package transfer_test

import (
	"net/http"
	"strings"
	"testing"
)

// fwRepos are a verifying Maven repository whose remote cannot be asked (an
// upload is held pending), one that takes only com.ours, and one without a
// firewall.
const fwRepos = `repositories:
  - { name: central, format: maven, type: proxy, remote: "https://central.example/maven2/", online: false }
  - { name: maven-verified, format: maven, type: hosted, firewall: { enabled: true, verify: true, verifyAgainst: central } }
  - { name: maven-ours, format: maven, type: hosted, firewall: { enabled: true, namespaces: ['^com\.ours[.:]'] } }
  - { name: maven-plain, format: maven, type: hosted }
`

const fwJar = "/org/example/app/1.0/app-1.0.jar"

func putApp(s *srv, repoName string) {
	s.t.Helper()
	s.must("PUT", "/repository/"+repoName+"/org/example/app/1.0/app-1.0.pom",
		[]byte("<project><modelVersion>4.0.0</modelVersion><groupId>org.example</groupId><artifactId>app</artifactId><version>1.0</version></project>"))
	s.must("PUT", "/repository/"+repoName+fwJar, []byte("jar-1.0"))
}

// An export leaves out what the upload firewall holds, and says how many.
func TestExportSkipsHeldFiles(t *testing.T) {
	root := t.TempDir()
	a := newSrv(t, root, fwRepos)
	putApp(a, "maven-verified")
	if code, _ := a.do("GET", "/repository/maven-verified"+fwJar, nil); code != http.StatusForbidden {
		t.Fatalf("GET of the pending jar: %d", code)
	}
	st := a.ok(a.start("export", map[string]any{"repositories": []string{"maven-verified"}, "destination": "d"}))
	if !strings.Contains(st.LastMessage, "2 files held by the upload firewall not exported") ||
		!strings.Contains(st.LastLog, "files the upload firewall holds (pending or rejected) were not exported") {
		t.Fatalf("export: %s\n%s", st.LastMessage, st.LastLog)
	}
	lines := readLines(t, root+"/d/"+st.ID+"/maven-verified/assets.jsonl")
	for _, l := range lines {
		if strings.HasSuffix(l.Path, ".jar") || strings.HasSuffix(l.Path, ".pom") {
			t.Errorf("a held file was exported: %s", l.Path)
		}
	}
}

// An import into a repository with a firewall judges each file as an
// upload: a refusal skips its component, a file held pending is written and
// not served.
func TestImportIntoFirewall(t *testing.T) {
	root := t.TempDir()
	a := newSrv(t, root, fwRepos)
	putApp(a, "maven-plain")
	exp := a.ok(a.start("export", map[string]any{"repositories": []string{"maven-plain"}, "destination": "d"}))

	b := newSrv(t, root, fwRepos)
	b.ok(b.start("import", map[string]any{"source": "d/" + exp.ID, "repositories": map[string]string{"maven-plain": "maven-verified"}}))
	if code, body := b.do("GET", "/repository/maven-verified"+fwJar, nil); code != http.StatusForbidden || !strings.Contains(string(body), "pending verification") {
		t.Fatalf("GET of the imported jar: %d %s", code, body)
	}

	st := b.start("import", map[string]any{"source": "d/" + exp.ID, "repositories": map[string]string{"maven-plain": "maven-ours"}})
	if st.LastResult != "Failed" || !strings.Contains(st.LastMessage, "components skipped") || !strings.Contains(st.LastLog, "outside the namespaces") {
		t.Fatalf("import into maven-ours: %s: %s\n%s", st.LastResult, st.LastMessage, st.LastLog)
	}
	for _, p := range []string{fwJar, "/org/example/app/1.0/app-1.0.pom"} {
		if code, _ := b.do("GET", "/repository/maven-ours"+p, nil); code != http.StatusNotFound {
			t.Errorf("GET %s of the refused component: %d, want 404", p, code)
		}
	}
}
