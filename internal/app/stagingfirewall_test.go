package app

import (
	"strings"
	"testing"
)

// The upload firewall of a staging move's destination judges what the move
// brings, as it judges an upload: a file held pending is moved and not
// served, directly or through a group, and a file it refuses fails its
// component, which stays in the source.
func TestStagingMoveIntoFirewall(t *testing.T) {
	e := newStagingEnv(t,
		// Offline: the remote cannot be asked, so a verified upload is pending.
		`{ name: central, format: maven, type: proxy, remote: "https://central.example/maven2/", online: false }`,
		`{ name: maven-verified, format: maven, type: hosted, firewall: { enabled: true, verify: true, verifyAgainst: central } }`,
		`{ name: maven-ours, format: maven, type: hosted, firewall: { enabled: true, namespaces: ['^com\.ours[.:]'] } }`,
		`{ name: maven-public, format: maven, type: group, members: [maven-verified] }`)
	e.putMaven("maven-staging", "org.example", "app", "1.0", "jar-1.0")
	const jar = "/org/example/app/1.0/app-1.0.jar"

	// Into the verifying repository: moved, held pending.
	res := e.json(200, "POST", "/-/api/staging/move?destination=maven-verified&repository=maven-staging&name=app&version=1.0", "ci", "")
	if !eq(moved(res, "components moved"), "org.example:app:1.0") {
		t.Fatalf("move: %v", res)
	}
	for _, repoName := range []string{"maven-verified", "maven-public"} {
		if b := e.want(403, "GET", "/repository/"+repoName+jar, "ci", ""); !strings.Contains(b, "pending verification") {
			t.Fatalf("GET from %s: %q", repoName, b)
		}
	}
	if b := e.want(200, "GET", "/-/api/firewall/uploads?repository=maven-verified", "admin", ""); !strings.Contains(b, `"state":"pending"`) ||
		!strings.Contains(b, "app-1.0.jar") {
		t.Fatalf("verdicts: %s", b)
	}

	// Into a repository of other namespaces: refused, nothing written, the
	// component stays in the source.
	e.putMaven("maven-staging", "org.example", "app", "2.0", "jar-2.0")
	res = e.json(409, "POST", "/-/api/staging/move?destination=maven-ours&repository=maven-staging&name=app&version=2.0", "ci", "")
	if !eq(moved(res, "components failed"), "org.example:app:2.0") {
		t.Fatalf("move: %v", res)
	}
	if f := res["data"].(map[string]any)["components failed"].([]any)[0].(map[string]any); !strings.Contains(f["error"].(string), "outside the namespaces") {
		t.Fatalf("failure: %v", f)
	}
	e.want(404, "GET", "/repository/maven-ours/org/example/app/2.0/app-2.0.pom", "ci", "")
	e.want(404, "GET", "/repository/maven-ours/org/example/app/2.0/app-2.0.jar", "ci", "")
	if b := e.want(200, "GET", "/repository/maven-staging/org/example/app/2.0/app-2.0.jar", "ci", ""); b != "jar-2.0" {
		t.Fatalf("the refused component left the source: %q", b)
	}
}
