package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/pgp"
)

const validYAML = `
anonymousRead: true
users:
  - name: admin
    passwordHash: "$2a$04$abcdefghijklmnopqrstuuJ8m5mQ0xkqmEoU5I2xP0x1Q3pYJ5K2e"
    roles: [admin]
  - name: ci
    passwordHash: "$2a$04$abcdefghijklmnopqrstuuJ8m5mQ0xkqmEoU5I2xP0x1Q3pYJ5K2e"
    roles: [deployer]
roles:
  deployer: { write: ["maven-releases"] }
repositories:
  - { name: maven-central,  format: maven, type: proxy, remote: "https://repo1.maven.org/maven2" }
  - { name: maven-releases, format: maven, type: hosted }
  - { name: maven-public,   format: maven, type: group, members: [maven-releases, maven-central], writeMember: maven-releases }
`

func TestParseAppliesDefaults(t *testing.T) {
	c, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8081" || c.BaseURL != "http://localhost:8081" || c.DataDir != "/data" || c.MemoryLimitMiB != 80 {
		t.Fatalf("server defaults not applied: %+v", c)
	}
	proxy := c.Repositories[0]
	if time.Duration(proxy.MetadataMaxAge) != 24*time.Hour || proxy.ContentMaxAge != Never || time.Duration(proxy.NegativeCacheTTL) != 10*time.Minute {
		t.Fatalf("proxy defaults not applied: %+v", proxy)
	}
	hosted := c.Repositories[1]
	if hosted.VersionPolicy != "release" || hosted.WritePolicy != "allow_once" {
		t.Fatalf("maven hosted defaults not applied: %+v", hosted)
	}
}

func TestParseDurations(t *testing.T) {
	c, err := Parse([]byte(`
repositories:
  - { name: p, format: maven, type: proxy, remote: "https://x.example/", metadataMaxAge: "30m", contentMaxAge: "-1", negativeCacheTTL: "1m" }
`))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Repositories[0]
	if time.Duration(r.MetadataMaxAge) != 30*time.Minute || r.ContentMaxAge != Never || time.Duration(r.NegativeCacheTTL) != time.Minute {
		t.Fatalf("durations: %+v", r)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]struct{ yaml, want string }{
		"unknown field":   {"bogus: 1\n", "field bogus not found"},
		"unknown format":  {"repositories: [{name: a, format: cran, type: hosted}]", `repository "a": unknown format "cran"`},
		"unknown type":    {"repositories: [{name: a, format: maven, type: virtual}]", `repository "a": unknown type "virtual"`},
		"duplicate name":  {"repositories: [{name: a, format: maven, type: hosted}, {name: a, format: maven, type: hosted}]", `duplicate repository name "a"`},
		"proxy no remote": {"repositories: [{name: a, format: maven, type: proxy}]", `repository "a": proxy needs an http(s) remote`},
		"missing member":  {"repositories: [{name: g, format: maven, type: group, members: [x]}]", `repository "g": unknown member "x"`},
		"cross format": {`repositories:
  - {name: n, format: npm, type: hosted}
  - {name: g, format: maven, type: group, members: [n]}`, `repository "g": member "n" has format npm`},
		"cycle": {`repositories:
  - {name: a, format: maven, type: group, members: [b]}
  - {name: b, format: maven, type: group, members: [a]}`, "group cycle"},
		"bad writeMember": {`repositories:
  - {name: h, format: maven, type: hosted}
  - {name: g, format: maven, type: group, members: [h], writeMember: x}`, `repository "g": writeMember "x" must be a hosted member`},
		"versionPolicy on npm": {"repositories: [{name: a, format: npm, type: hosted, versionPolicy: release}]", `repository "a": versionPolicy is only valid for maven`},
		"unknown role":         {"users: [{name: u, passwordHash: x, roles: [nope]}]", `user "u": unknown role "nope"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Problems in the repositories section are reported in
			// RepositoriesErr, and problems with users and roles in AccessErr,
			// not by Parse (plan 9 fix round 1, plan 12 fix round 1).
			c, err := Parse([]byte(tc.yaml))
			if err == nil {
				err = errors.Join(c.RepositoriesErr, c.AccessErr, c.SettingsErr)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestInvalidRepositoriesSectionDoesNotFailParse(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"invalid":       {"repositories: [{name: a, format: cran, type: hosted}]", `repository "a": unknown format "cran"`},
		"unknown field": {"repositories: [{name: a, format: maven, type: hosted, bogus: 1}]", "field bogus not found"},
		"bad duration":  {"repositories: [{name: a, format: maven, type: proxy, remote: 'https://x/', contentMaxAge: soon}]", `invalid duration "soon"`},
		"not a list":    {"repositories: 5", "repositories"},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := Parse([]byte("listen: ':9000'\n" + tc.yaml + "\nusers: [{name: u, passwordHash: x}]\n"))
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			if c.RepositoriesErr == nil || !strings.Contains(c.RepositoriesErr.Error(), tc.want) {
				t.Fatalf("RepositoriesErr = %v, want %q", c.RepositoriesErr, tc.want)
			}
			if c.Listen != ":9000" || len(c.Users) != 1 {
				t.Fatalf("the rest of the file was not parsed: %+v", c)
			}
		})
	}
	// The rest of the file is still checked strictly.
	if _, err := Parse([]byte("repositories: [{name: a, format: cran, type: hosted}]\nbogus: 1\n")); err == nil ||
		!strings.Contains(err.Error(), "field bogus not found") {
		t.Fatalf("top-level unknown field: %v", err)
	}
	// Users and roles are validated too, but reported in AccessErr: they only
	// matter until the first import (plan 12 fix round 1).
	if c, err := Parse([]byte("users: [{name: u, passwordHash: x, roles: [nope]}]\n")); err != nil || c.AccessErr == nil ||
		!strings.Contains(c.AccessErr.Error(), `unknown role "nope"`) {
		t.Fatalf("users section: %v %v", err, c)
	}
	c, err := Parse([]byte(validYAML))
	if err != nil || c.RepositoriesErr != nil || len(c.Repositories) != 3 {
		t.Fatalf("valid: %v %v %d", err, c.RepositoriesErr, len(c.Repositories))
	}
}

func TestMaxUploadDefault(t *testing.T) {
	c, err := Parse([]byte("{}"))
	if err != nil || c.MaxUploadMiB != 1024 {
		t.Fatalf("MaxUploadMiB = %d err=%v", c.MaxUploadMiB, err)
	}
	// maxUploadMiB and baseURL are import-only: problems are reported in
	// SettingsErr, not by Parse, so a stale value cannot block a later start.
	for _, y := range []string{"maxUploadMiB: -1\n", "maxUploadMiB: 1048577\n"} {
		c, err := Parse([]byte(y))
		if err != nil || c.SettingsErr == nil {
			t.Fatalf("%q: err=%v SettingsErr=%v", y, err, c.SettingsErr)
		}
	}
	if c, err := Parse([]byte("maxUploadMiB: 1048576\n")); err != nil || c.SettingsErr != nil {
		t.Fatalf("1 TiB must be accepted: %v %v", err, c.SettingsErr)
	}
	if c, err := Parse([]byte("baseURL: ftp://x\n")); err != nil || c.SettingsErr == nil {
		t.Fatalf("bad baseURL: err=%v SettingsErr=%v", err, c.SettingsErr)
	}
}

// QA N-24: user info in baseURL would reach every client in the URLs built
// on it, and a '?' or '#' would cut them; the error never repeats a password.
func TestBaseURLNoUserInfoQueryOrFragment(t *testing.T) {
	for _, v := range []string{"http://ci:s3cret@repo.example", "http://repo.example/path?q=1", "http://repo.example/path#f", "http://repo.example?", "http://repo.example/#"} {
		c, err := Parse([]byte("baseURL: \"" + v + "\"\n"))
		if err != nil || c.SettingsErr == nil || strings.Contains(c.SettingsErr.Error(), "s3cret") {
			t.Fatalf("%q: err=%v SettingsErr=%v", v, err, c.SettingsErr)
		}
	}
	for _, v := range []string{"https://repo.example", "http://repo.example:8081/nexus", "http://[::1]:8081"} {
		if c, err := Parse([]byte("baseURL: \"" + v + "\"\n")); err != nil || c.SettingsErr != nil {
			t.Fatalf("%q: err=%v SettingsErr=%v", v, err, c.SettingsErr)
		}
	}
}

func TestRepositoryOnlineDefault(t *testing.T) {
	var r Repository
	if !r.IsOnline() {
		t.Fatal("unset online must read as online")
	}
	ApplyRepositoryDefaults(&r)
	if r.Online == nil || !*r.Online {
		t.Fatalf("defaults: %v", r.Online)
	}
	off := false
	r.Online = &off
	ApplyRepositoryDefaults(&r)
	if r.IsOnline() {
		t.Fatal("explicit offline was overwritten")
	}
	// A stored row from before plan 12 has no online key.
	var old Repository
	if err := json.Unmarshal([]byte(`{"name":"a","format":"npm","type":"hosted"}`), &old); err != nil || !old.IsOnline() {
		t.Fatalf("old row: %v online=%v", err, old.IsOnline())
	}
	b, _ := json.Marshal(r)
	var back Repository
	if err := json.Unmarshal(b, &back); err != nil || back.IsOnline() {
		t.Fatalf("offline did not round-trip: %s", b)
	}
}

func TestRepositoryBlobStoreDefault(t *testing.T) {
	// Non-group repositories default to the "default" store.
	for _, typ := range []string{"hosted", "proxy"} {
		r := Repository{Name: "r", Format: "maven", Type: typ, Remote: "https://x.example/"}
		ApplyRepositoryDefaults(&r)
		if r.BlobStore != "default" {
			t.Fatalf("%s: blobStore = %q, want default", typ, r.BlobStore)
		}
	}
	// An explicit store is kept.
	r := Repository{Name: "r", Format: "maven", Type: "hosted", BlobStore: "fast"}
	ApplyRepositoryDefaults(&r)
	if r.BlobStore != "fast" {
		t.Fatalf("explicit blobStore overwritten: %q", r.BlobStore)
	}
	// Groups get no store.
	g := Repository{Name: "g", Format: "maven", Type: "group", Members: []string{"r"}}
	ApplyRepositoryDefaults(&g)
	if g.BlobStore != "" {
		t.Fatalf("group blobStore = %q, want empty", g.BlobStore)
	}
	// A stored row from before plan 12 has no blobStore key; it resolves to
	// default at routing time (empty here).
	var old Repository
	if err := json.Unmarshal([]byte(`{"name":"a","format":"npm","type":"hosted"}`), &old); err != nil || old.BlobStore != "" {
		t.Fatalf("old row: %v blobStore=%q", err, old.BlobStore)
	}
}

func TestValidateRepositoriesRejectsGroupBlobStore(t *testing.T) {
	list := []Repository{
		{Name: "h", Format: "maven", Type: "hosted"},
		{Name: "g", Format: "maven", Type: "group", Members: []string{"h"}, BlobStore: "fast"},
	}
	for i := range list {
		ApplyRepositoryDefaults(&list[i])
	}
	err := ValidateRepositories(list)
	if err == nil || !strings.Contains(err.Error(), "groups have no blob store") {
		t.Fatalf("expected group blob-store rejection, got %v", err)
	}
}

func TestRoleNamingUnknownRepoIsAccepted(t *testing.T) {
	// The repository may live in the metadata database (plan 9 Decision 2).
	if _, err := Parse([]byte("roles: {r: {write: [nope]}}")); err != nil {
		t.Fatalf("role naming an unknown repository: %v", err)
	}
}

func TestValidateRepositoriesCatchesEveryRule(t *testing.T) {
	cases := map[string]struct {
		repos []Repository
		want  string
	}{
		"invalid name":    {[]Repository{{Name: "a/b", Format: "maven", Type: "hosted"}}, `invalid repository name "a/b"`},
		"empty name":      {[]Repository{{Format: "maven", Type: "hosted"}}, `invalid repository name ""`},
		"duplicate":       {[]Repository{{Name: "a", Format: "maven", Type: "hosted"}, {Name: "a", Format: "maven", Type: "hosted"}}, `duplicate repository name "a"`},
		"unknown format":  {[]Repository{{Name: "a", Format: "cran", Type: "hosted"}}, `repository "a": unknown format "cran"`},
		"unknown type":    {[]Repository{{Name: "a", Format: "maven", Type: "virtual"}}, `repository "a": unknown type "virtual"`},
		"proxy no remote": {[]Repository{{Name: "a", Format: "maven", Type: "proxy", Remote: "ftp://x"}}, `repository "a": proxy needs an http(s) remote`},
		"group no member": {[]Repository{{Name: "g", Format: "maven", Type: "group"}}, `repository "g": group needs members`},
		"members on hosted": {[]Repository{{Name: "a", Format: "maven", Type: "hosted", WriteMember: "x"}},
			`repository "a": members/writeMember are only valid for groups`},
		"versionPolicy npm":   {[]Repository{{Name: "a", Format: "npm", Type: "hosted", VersionPolicy: "release"}}, `repository "a": versionPolicy is only valid for maven`},
		"bad versionPolicy":   {[]Repository{{Name: "a", Format: "maven", Type: "hosted", VersionPolicy: "odd"}}, `repository "a": unknown versionPolicy "odd"`},
		"bad writePolicy":     {[]Repository{{Name: "a", Format: "maven", Type: "hosted", WritePolicy: "maybe"}}, `repository "a": unknown writePolicy "maybe"`},
		"depth on raw":        {[]Repository{{Name: "a", Format: "raw", Type: "hosted", Depth: 1}}, `repository "a": depth is only valid for yum hosted repositories`},
		"depth on yum proxy":  {[]Repository{{Name: "a", Format: "yum", Type: "proxy", Remote: "https://x.example/", Depth: 1}}, `repository "a": depth is only valid for yum hosted repositories`},
		"bad depth":           {[]Repository{{Name: "a", Format: "yum", Type: "hosted", Depth: 6}}, `repository "a": depth must be 0 to 5`},
		"negative depth":      {[]Repository{{Name: "a", Format: "yum", Type: "hosted", Depth: -1}}, `repository "a": depth must be 0 to 5`},
		"missing member":      {[]Repository{{Name: "g", Format: "maven", Type: "group", Members: []string{"x"}}}, `repository "g": unknown member "x"`},
		"gitlfs proxy":        {[]Repository{{Name: "a", Format: "gitlfs", Type: "proxy", Remote: "https://x.example/"}}, `repository "a": gitlfs supports hosted repositories only`},
		"gitlfs group":        {[]Repository{{Name: "h", Format: "gitlfs", Type: "hosted"}, {Name: "g", Format: "gitlfs", Type: "group", Members: []string{"h"}}}, `repository "g": gitlfs supports hosted repositories only`},
		"p2 hosted":           {[]Repository{{Name: "a", Format: "p2", Type: "hosted"}}, `repository "a": p2 supports proxy and group repositories only`},
		"cross format member": {[]Repository{{Name: "n", Format: "npm", Type: "hosted"}, {Name: "g", Format: "maven", Type: "group", Members: []string{"n"}}}, `repository "g": member "n" has format npm`},
		"bad writeMember": {[]Repository{{Name: "p", Format: "maven", Type: "proxy", Remote: "https://x.example/"},
			{Name: "g", Format: "maven", Type: "group", Members: []string{"p"}, WriteMember: "p"}}, `repository "g": writeMember "p" must be a hosted member`},
		"cleanupPolicy on group": {[]Repository{{Name: "h", Format: "maven", Type: "hosted"},
			{Name: "g", Format: "maven", Type: "group", Members: []string{"h"}, CleanupPolicy: "p"}},
			`repository "g": cleanupPolicy is only valid for hosted and proxy repositories`},
		"cleanupPolicy on cargo hosted": {[]Repository{{Name: "c", Format: "cargo", Type: "hosted", CleanupPolicy: "p"}},
			`repository "c": cleanup is not supported for cargo hosted repositories`},
		"cycle": {[]Repository{{Name: "a", Format: "maven", Type: "group", Members: []string{"b"}},
			{Name: "b", Format: "maven", Type: "group", Members: []string{"a"}}}, "group cycle involving repository"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := ValidateRepositories(tc.repos)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	ok := []Repository{
		{Name: "h", Format: "maven", Type: "hosted", WritePolicy: "allow", VersionPolicy: "mixed"},
		{Name: "p", Format: "maven", Type: "proxy", Remote: "https://x.example/", CleanupPolicy: "pol"},
		{Name: "g", Format: "maven", Type: "group", Members: []string{"h", "p"}, WriteMember: "h"},
		{Name: "cp", Format: "cargo", Type: "proxy", Remote: "https://x.example/", CleanupPolicy: "pol"},
		{Name: "dh", Format: "docker", Type: "hosted"},
		{Name: "dp", Format: "docker", Type: "proxy", Remote: "https://registry-1.docker.io"},
		{Name: "dg", Format: "docker", Type: "group", Members: []string{"dh", "dp"}},
		{Name: "p2p", Format: "p2", Type: "proxy", Remote: "https://download.eclipse.org/releases/2024-09/", CleanupPolicy: "pol"},
		{Name: "p2g", Format: "p2", Type: "group", Members: []string{"p2p"}},
	}
	if err := ValidateRepositories(ok); err != nil {
		t.Fatalf("valid list: %v", err)
	}
}

func TestValidateRepositoriesReturnsEveryError(t *testing.T) {
	err := ValidateRepositories([]Repository{
		{Name: "a", Format: "cran", Type: "hosted"},
		{Name: "b", Format: "maven", Type: "virtual"},
	})
	u, ok := err.(interface{ Unwrap() []error })
	if !ok || len(u.Unwrap()) != 2 {
		t.Fatalf("want 2 joined errors, got %v", err)
	}
}

func TestApplyRepositoryDefaults(t *testing.T) {
	p := Repository{Name: "p", Format: "npm", Type: "proxy"}
	ApplyRepositoryDefaults(&p)
	if time.Duration(p.MetadataMaxAge) != 24*time.Hour || p.ContentMaxAge != Never || time.Duration(p.NegativeCacheTTL) != 10*time.Minute {
		t.Fatalf("proxy defaults: %+v", p)
	}
	h := Repository{Name: "h", Format: "maven", Type: "hosted"}
	ApplyRepositoryDefaults(&h)
	if h.WritePolicy != "allow_once" || h.VersionPolicy != "release" {
		t.Fatalf("hosted defaults: %+v", h)
	}
}

func TestDurationJSON(t *testing.T) {
	type wrap struct {
		D Duration `json:"d"`
	}
	for _, tc := range []struct {
		d    Duration
		json string
	}{
		{Duration(24 * time.Hour), `{"d":"24h"}`},
		{Duration(10 * time.Minute), `{"d":"10m"}`},
		{Duration(90 * time.Second), `{"d":"90s"}`},
		{Never, `{"d":"-1"}`},
		{0, `{"d":""}`},
	} {
		b, err := json.Marshal(wrap{tc.d})
		if err != nil || string(b) != tc.json {
			t.Fatalf("marshal %d = %s, %v; want %s", tc.d, b, err, tc.json)
		}
		var back wrap
		if err := json.Unmarshal(b, &back); err != nil || back.D != tc.d {
			t.Fatalf("unmarshal %s = %d, %v", b, back.D, err)
		}
	}
	var w wrap
	if err := json.Unmarshal([]byte(`{"d":"1h30m"}`), &w); err != nil || time.Duration(w.D) != 90*time.Minute {
		t.Fatalf("1h30m = %d, %v", w.D, err)
	}
	for _, bad := range []string{`{"d":"soon"}`, `{"d":5}`} {
		if err := json.Unmarshal([]byte(bad), &w); err == nil {
			t.Fatalf("%s must fail", bad)
		}
	}
}

func TestRepositoryJSONRoundTrip(t *testing.T) {
	yes := true
	r := Repository{Name: "p", Format: "maven", Type: "proxy", Remote: "https://x.example/",
		RemoteAuth:     &RemoteAuth{Username: "u", Password: "pw", BearerToken: "tok"},
		MetadataMaxAge: Duration(time.Hour), ContentMaxAge: Never, NegativeCacheTTL: Duration(time.Minute),
		AnonymousRead: &yes}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"contentMaxAge":"-1"`) || !strings.Contains(string(b), `"name":"p"`) {
		t.Fatalf("json = %s", b)
	}
	var back Repository
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, r) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", back, r)
	}
}

func TestValidateRepositoriesAcceptsNameCreate(t *testing.T) {
	// "create" is only refused by the UI's create endpoint; a stored one must not block startup.
	if err := ValidateRepositories([]Repository{{Name: "create", Format: "maven", Type: "hosted"}}); err != nil {
		t.Fatal(err)
	}
}

// QA N-29: the key file for stored secrets is a regular, always-read key.
func TestSecretKeyFile(t *testing.T) {
	if c, err := Parse([]byte("secretKeyFile: /run/secrets/key\n")); err != nil || c.SecretKeyFile != "/run/secrets/key" {
		t.Fatalf("secretKeyFile = %q, %v", c.SecretKeyFile, err)
	}
}

func TestDatabase(t *testing.T) {
	c, err := Parse([]byte("database:\n  url: postgres://cc@db:5432/cc\n  maxConns: 20\n"))
	if err != nil || c.Database.URL != "postgres://cc@db:5432/cc" || c.Database.MaxConns != 20 {
		t.Fatalf("database = %+v, %v", c.Database, err)
	}
	if c, err := Parse([]byte("{}")); err != nil || c.Database != (Database{}) {
		t.Fatalf("default database = %+v, %v; want none (the environment may give the URL)", c.Database, err)
	}
	for _, bad := range []string{"-1", "1001"} {
		if _, err := Parse([]byte("database: {maxConns: " + bad + "}\n")); err == nil || !strings.Contains(err.Error(), "database.maxConns") {
			t.Fatalf("maxOpenConns %s: %v", bad, err)
		}
	}
}

func TestTaskRunTimeoutHours(t *testing.T) {
	if c, err := Parse([]byte("{}\n")); err != nil || c.TaskRunTimeoutHours != 0 {
		t.Fatalf("default = %d err=%v", c.TaskRunTimeoutHours, err)
	}
	if c, err := Parse([]byte("taskRunTimeoutHours: 24\n")); err != nil || c.TaskRunTimeoutHours != 24 {
		t.Fatalf("24: %d %v", c.TaskRunTimeoutHours, err)
	}
	for _, bad := range []string{"-1", "721"} {
		if _, err := Parse([]byte("taskRunTimeoutHours: " + bad + "\n")); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}

func TestS3(t *testing.T) {
	if c, err := Parse([]byte("{}\n")); err != nil || c.S3.Listen != "" || c.S3.Region != "us-east-1" {
		t.Fatalf("default = %+v err=%v", c.S3, err)
	}
	if c, err := Parse([]byte("s3: {listen: \":9000\", region: eu-west-1}\n")); err != nil || c.S3.Listen != ":9000" || c.S3.Region != "eu-west-1" {
		t.Fatalf("set: %+v %v", c.S3, err)
	}
	for _, bad := range []string{"s3: {region: \"EU West\"}", "s3: {listen: \":8081\"}", "s3: {port: 9000}"} {
		if _, err := Parse([]byte(bad + "\n")); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}

func TestMetricsFlushSeconds(t *testing.T) {
	c, err := Parse([]byte("{}"))
	if err != nil || c.MetricsFlushSeconds != 30 {
		t.Fatalf("default = %d err=%v", c.MetricsFlushSeconds, err)
	}
	if c, err = Parse([]byte("metricsFlushSeconds: 5\n")); err != nil || c.MetricsFlushSeconds != 5 {
		t.Fatalf("5: %d %v", c.MetricsFlushSeconds, err)
	}
	for _, bad := range []string{"-1", "3601"} {
		if _, err := Parse([]byte("metricsFlushSeconds: " + bad + "\n")); err == nil {
			t.Fatalf("%s must fail", bad)
		}
	}
}

func TestPresentKeys(t *testing.T) {
	c, err := Parse([]byte("listen: ':9000'\nanonymousRead: false\nrepositories: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Present["listen"] || !c.Present["anonymousRead"] || !c.Present["repositories"] || c.Present["baseURL"] || len(c.Present) != 3 {
		t.Fatalf("Present = %v", c.Present)
	}
}

// QA L-9 + final review C1: duplicate group members and negative durations
// are rejected for a definition being created, updated or imported
// (ValidateDefinition), but stored rows decode and load (NormalizeStored).
func TestValidateDefinitionRejectsDuplicateMemberAndNegative(t *testing.T) {
	err := ValidateDefinition(Repository{Name: "g", Format: "maven", Type: "group", Members: []string{"h", "h"}})
	if err == nil || !strings.Contains(err.Error(), `duplicate member "h"`) {
		t.Fatalf("err = %v", err)
	}
	err = ValidateDefinition(Repository{Name: "p", NegativeCacheTTL: Duration(-5 * time.Minute)})
	if err == nil || !strings.Contains(err.Error(), "negativeCacheTTL") {
		t.Fatalf("err = %v", err)
	}
	if err := ValidateDefinition(Repository{Name: "p", ContentMaxAge: Never}); err != nil {
		t.Fatalf("-1: %v", err)
	}
	// The whole-list check does not hold other rows to these rules.
	if err := ValidateRepositories([]Repository{
		{Name: "h", Format: "maven", Type: "hosted", NegativeCacheTTL: Duration(-time.Second)},
		{Name: "g", Format: "maven", Type: "group", Members: []string{"h", "h"}},
	}); err != nil {
		t.Fatalf("ValidateRepositories: %v", err)
	}
}

func TestImportSectionRejectsDuplicateMemberAndNegative(t *testing.T) {
	c, err := Parse([]byte("repositories:\n" +
		"  - { name: h, format: maven, type: hosted, negativeCacheTTL: -5m }\n" +
		"  - { name: g, format: maven, type: group, members: [h, h] }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.RepositoriesErr == nil || !strings.Contains(c.RepositoriesErr.Error(), "negativeCacheTTL") ||
		!strings.Contains(c.RepositoriesErr.Error(), `duplicate member "h"`) {
		t.Fatalf("RepositoriesErr = %v", c.RepositoriesErr)
	}
}

func TestStoredLegacyDefinitionDecodesAndNormalizes(t *testing.T) {
	var r Repository
	if err := json.Unmarshal([]byte(`{"name":"p","negativeCacheTTL":"-5m","metadataMaxAge":"-1","members":["a","b","a"]}`), &r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.NegativeCacheTTL != Duration(-5*time.Minute) {
		t.Fatalf("decoded %v", r.NegativeCacheTTL)
	}
	notes := NormalizeStored(&r)
	if len(notes) != 2 || r.NegativeCacheTTL != 0 || r.MetadataMaxAge != Never || !slices.Equal(r.Members, []string{"a", "b"}) {
		t.Fatalf("notes=%v r=%+v", notes, r)
	}
	if notes := NormalizeStored(&r); notes != nil {
		t.Fatalf("second pass: %v", notes)
	}
}

// Remote fetches refuse a host that is not ASCII (net/http would map
// fullwidth digits and dots to an address the egress checks never saw), so a
// new definition must use the punycode form; a stored row still loads.
func TestValidateDefinitionRejectsNonASCIIRemoteHost(t *testing.T) {
	for remote, ok := range map[string]bool{
		"https://bücher.example/":             false,
		"https://１０．１/":                       false,
		"https://%EF%BC%91%EF%BC%90.example/": false, // the host is decoded
		"https://xn--bcher-kva.example/":      true,
		"https://repo.example/bücher/":        true, // only the host counts
	} {
		r := Repository{Name: "p", Format: "maven", Type: "proxy", Remote: remote}
		if err := ValidateDefinition(r); ok && err != nil || !ok && (err == nil || !strings.Contains(err.Error(), "punycode")) {
			t.Errorf("%s: err = %v", remote, err)
		}
		if err := ValidateRepositories([]Repository{r}); err != nil {
			t.Errorf("%s: stored row refused: %v", remote, err)
		}
	}
}

// QA L-9: a remote belongs to a proxy and a versionPolicy never to a group.
// New definitions are refused; stored ones load with the fields dropped.
func TestValidateDefinitionTypeFields(t *testing.T) {
	for _, c := range []struct {
		r    Repository
		want string
	}{
		{Repository{Name: "h", Format: "maven", Type: "hosted", Remote: "https://repo1.example.org/"}, "only valid for proxy"},
		{Repository{Name: "h", Format: "npm", Type: "hosted", RemoteAuth: &RemoteAuth{Username: "u"}}, "only valid for proxy"},
		{Repository{Name: "g", Format: "maven", Type: "group", Members: []string{"h"}, Remote: "https://x.example/"}, "only valid for proxy"},
		{Repository{Name: "g", Format: "maven", Type: "group", Members: []string{"h"}, VersionPolicy: "release"}, "versionPolicy is not valid for group"},
		{Repository{Name: "p", Format: "maven", Type: "proxy", Remote: "https://x.example/", VersionPolicy: "release"}, ""},
		{Repository{Name: "h", Format: "maven", Type: "hosted", VersionPolicy: "snapshot"}, ""},
	} {
		err := ValidateDefinition(c.r)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: err = %v, want %q", c.r, err, c.want)
		}
	}
	r := Repository{Name: "g", Format: "maven", Type: "group", Members: []string{"h"}, VersionPolicy: "mixed",
		Remote: "https://x.example/", RemoteAuth: &RemoteAuth{Username: "u"}}
	if notes := NormalizeStored(&r); len(notes) != 2 || r.Remote != "" || r.RemoteAuth != nil || r.VersionPolicy != "" {
		t.Fatalf("notes=%v r=%+v", notes, r)
	}
	if err := ValidateDefinition(r); err != nil {
		t.Fatalf("normalized row: %v", err)
	}
	p := Repository{Name: "p", Format: "maven", Type: "proxy", Remote: "https://x.example/", VersionPolicy: "release"}
	if notes := NormalizeStored(&p); notes != nil || p.Remote == "" || p.VersionPolicy != "release" {
		t.Fatalf("proxy changed: %v %+v", notes, p)
	}
}

// A terraform hosted repository may carry the GPG public key its provider
// download documents list; it must parse as an OpenPGP public key block.
func TestTerraformSettings(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "pgp", "testdata", "rsa2048.asc"))
	if err != nil {
		t.Fatal(err)
	}
	k, err := pgp.ParsePrivateKey(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateDefinition(Repository{Name: "tf", Format: "terraform", Type: "hosted", GPGPublicKey: k.PublicKey()}); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for name, c := range map[string]struct {
		r    Repository
		want string
	}{
		"on a proxy":  {Repository{Name: "p", Format: "terraform", Type: "proxy", Remote: "https://registry.terraform.io/", GPGPublicKey: k.PublicKey()}, "only valid for terraform hosted"},
		"on helm":     {Repository{Name: "h", Format: "helm", Type: "hosted", GPGPublicKey: k.PublicKey()}, "only valid for terraform hosted"},
		"private key": {Repository{Name: "tf", Format: "terraform", Type: "hosted", GPGPublicKey: string(b)}, "gpgPublicKey: not an ASCII-armored pgp public key block"},
	} {
		if err := ValidateDefinition(c.r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if err := ValidateRepositories([]Repository{{Name: "a", Format: "terraform", Type: "hosted"}, {Name: "p", Format: "terraform", Type: "proxy", Remote: "https://registry.terraform.io/"},
		{Name: "g", Format: "terraform", Type: "group", Members: []string{"a", "p"}, WriteMember: "a"}}); err != nil {
		t.Fatalf("terraform list: %v", err)
	}
}

func TestAptSettings(t *testing.T) {
	key, err := os.ReadFile(filepath.Join("..", "pgp", "testdata", "rsa2048.asc"))
	if err != nil {
		t.Fatal(err)
	}
	r := Repository{Name: "a", Format: "apt", Type: "hosted"}
	ApplyRepositoryDefaults(&r)
	if r.Distribution != "stable" || r.Component != "main" || r.WritePolicy != "allow_once" {
		t.Fatalf("defaults: %+v", r)
	}
	p := Repository{Name: "p", Format: "apt", Type: "proxy", Remote: "https://deb.debian.org/debian/"}
	ApplyRepositoryDefaults(&p)
	if p.Distribution != "" || p.Component != "" {
		t.Fatalf("a proxy has no distribution: %+v", p)
	}
	ok := Repository{Name: "a", Format: "apt", Type: "hosted", Distribution: "bookworm-updates", Component: "main", SigningKey: string(key)}
	if err := ValidateDefinition(ok); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for name, c := range map[string]struct {
		r    Repository
		want string
	}{
		"on maven":     {Repository{Name: "m", Format: "maven", Type: "hosted", Distribution: "stable"}, "only valid for apt hosted"},
		"on apt proxy": {Repository{Name: "p", Format: "apt", Type: "proxy", Remote: "https://x/", SigningKey: string(key)}, "only valid for apt hosted"},
		"bad name":     {Repository{Name: "a", Format: "apt", Type: "hosted", Distribution: "../x"}, `distribution "../x"`},
		"bad key":      {Repository{Name: "a", Format: "apt", Type: "hosted", SigningKey: "nope"}, "signingKey: not an ASCII-armored"},
	} {
		if err := ValidateDefinition(c.r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if err := ValidateRepositories([]Repository{{Name: "a", Format: "apt", Type: "hosted"}, {Name: "p", Format: "apt", Type: "proxy", Remote: "https://x/"},
		{Name: "g", Format: "apt", Type: "group", Members: []string{"a", "p"}, WriteMember: "a"}}); err != nil {
		t.Fatalf("apt list: %v", err)
	}
}

// mergeMembers is a setting of the groups that would merge by package name,
// and of yum groups, which merge by path.
func TestValidateDefinitionMergeMembers(t *testing.T) {
	const want = "mergeMembers is only valid for npm, pypi, r, conda and yum groups"
	for _, r := range []Repository{
		{Name: "a", Format: "npm", Type: "hosted", MergeMembers: true},
		{Name: "y", Format: "yum", Type: "hosted", MergeMembers: true},
		{Name: "g", Format: "maven", Type: "group", Members: []string{"h"}, MergeMembers: true},
	} {
		if err := ValidateDefinition(r); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s %s: %v", r.Format, r.Type, err)
		}
	}
	for _, format := range []string{"npm", "pypi", "r", "conda", "yum"} {
		if err := ValidateDefinition(Repository{Name: "g", Format: format, Type: "group", Members: []string{"h"}, MergeMembers: true}); err != nil {
			t.Errorf("%s group: %v", format, err)
		}
	}
}

func TestClusterConfig(t *testing.T) {
	t.Setenv(ClusterAdvertiseURLEnv, "")
	t.Setenv(ClusterReplicationEnv, "")
	t.Setenv(ClusterListenEnv, "")

	c, err := Parse([]byte("{}\n"))
	if err != nil || c.Cluster.Replication {
		t.Fatalf("no section: %+v %v", c.Cluster, err)
	}
	if c.Cluster.Listen != ":8082" || c.Cluster.RepairEvery != Duration(24*time.Hour) || c.Cluster.RepairRateMiB != 100 {
		t.Fatalf("defaults = %+v", c.Cluster)
	}
	// repairRateMiB defaults to 100 only when absent: 0 is unlimited.
	for doc, want := range map[string]int{"cluster: {listen: \":8081\"}\n": 100, "cluster: {repairRateMiB: 0}\n": 0} {
		if c, err := Parse([]byte(doc)); err != nil || c.Cluster.RepairRateMiB != want {
			t.Fatalf("%q: repairRateMiB %d (%v), want %d", doc, c.Cluster.RepairRateMiB, err, want)
		}
	}
	// With replication off the other keys are not checked.
	if _, err := Parse([]byte("cluster: {listen: \":8081\"}\n")); err != nil {
		t.Fatalf("off, same port: %v", err)
	}
	if _, err := Parse([]byte("cluster: {advertiseURL: nope, repairRateMiB: -1, tls: {certFile: c.pem}}\n")); err != nil {
		t.Fatalf("off: %v", err)
	}

	c, err = Parse([]byte(`
cluster:
  replication: true
  listen: ":9100"
  advertiseURL: "https://cc-1.internal:9100/"
  tls: {certFile: c.pem, keyFile: k.pem, caFile: ca.pem}
  repairEvery: 1h
  repairRateMiB: 5
`))
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	want := Cluster{Replication: true, Listen: ":9100", AdvertiseURL: "https://cc-1.internal:9100",
		TLS:         ClusterTLS{CertFile: "c.pem", KeyFile: "k.pem", CAFile: "ca.pem"},
		RepairEvery: Duration(time.Hour), RepairRateMiB: 5}
	if c.Cluster != want {
		t.Fatalf("set = %+v, want %+v", c.Cluster, want)
	}

	const on = "cluster:\n  replication: true\n"
	const ok = on + "  advertiseURL: http://cc-1:8082\n"
	for name, bad := range map[string]struct{ yaml, want string }{
		"no url":       {on, "cluster.advertiseURL is required with cluster.replication"},
		"relative":     {on + "  advertiseURL: cc-1:8082\n", "cluster.advertiseURL must be"},
		"path only":    {on + "  advertiseURL: /cc\n", "cluster.advertiseURL must be"},
		"other scheme": {on + "  advertiseURL: ftp://cc-1\n", "cluster.advertiseURL must be"},
		"no host":      {on + "  advertiseURL: \"http://\"\n", "cluster.advertiseURL must be"},
		"no hostname":  {on + "  advertiseURL: http://:8082\n", "cluster.advertiseURL must be"},
		"user info":    {on + "  advertiseURL: http://u:hunter2@cc-1:8082\n", "cluster.advertiseURL must be"},
		"query":        {on + "  advertiseURL: http://cc-1:8082?a=1\n", "cluster.advertiseURL must be"},
		"empty query":  {on + "  advertiseURL: http://cc-1:8082?\n", "cluster.advertiseURL must be"},
		"fragment":     {on + "  advertiseURL: \"http://cc-1:8082#x\"\n", "cluster.advertiseURL must be"},
		"on listen":    {ok + "  listen: \":8081\"\n", "cluster.listen must differ from listen and s3.listen"},
		"set listen":   {ok + "listen: \":8082\"\n", "cluster.listen must differ from listen and s3.listen"},
		"on s3.listen": {ok + "s3: {listen: \":8082\"}\n", "cluster.listen must differ from listen and s3.listen"},
		"cert only":    {ok + "  tls: {certFile: c.pem}\n", "cluster.tls.certFile and cluster.tls.keyFile"},
		"key only":     {ok + "  tls: {keyFile: k.pem}\n", "cluster.tls.certFile and cluster.tls.keyFile"},
		"repair off":   {ok + "  repairEvery: 0s\n", "cluster.repairEvery"},
		"repair never": {ok + "  repairEvery: \"-1\"\n", "cluster.repairEvery"},
		"rate":         {ok + "  repairRateMiB: -1\n", "cluster.repairRateMiB"},
	} {
		_, err := Parse([]byte(bad.yaml))
		if err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: %v, want %q", name, err, bad.want)
		} else if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "cc-1") {
			t.Errorf("%s: error repeats the URL: %v", name, err)
		}
	}

	// The environment variable wins over the file, and is checked like it.
	t.Setenv(ClusterAdvertiseURLEnv, "http://pod-0.cc:8082")
	for _, y := range []string{on, ok} {
		if c, err := Parse([]byte(y)); err != nil || c.Cluster.AdvertiseURL != "http://pod-0.cc:8082" {
			t.Fatalf("env: %+v %v", c, err)
		}
	}
	t.Setenv(ClusterAdvertiseURLEnv, "http://pod-0.cc:8082/")
	if c, err := Parse([]byte(on)); err != nil || c.Cluster.AdvertiseURL != "http://pod-0.cc:8082" {
		t.Fatalf("env trailing slash: %+v %v", c, err)
	}
	t.Setenv(ClusterAdvertiseURLEnv, "pod-0:8082")
	if _, err := Parse([]byte(ok)); err == nil || !strings.Contains(err.Error(), "cluster.advertiseURL must be") {
		t.Fatalf("bad env: %v", err)
	}
}

// The Helm chart turns replication on through the environment, so that a
// config.yaml of the user's own (config.existingSecret) needs no cluster
// section: the variables win over the file, and are checked like it.
func TestClusterEnv(t *testing.T) {
	t.Setenv(ClusterAdvertiseURLEnv, "http://pod-0.cc:9100")
	t.Setenv(ClusterReplicationEnv, "true")
	t.Setenv(ClusterListenEnv, ":9100")
	for _, y := range []string{"{}\n", "cluster: {replication: false, listen: \":9200\"}\n"} {
		c, err := Parse([]byte(y))
		if err != nil || !c.Cluster.Replication || c.Cluster.Listen != ":9100" {
			t.Fatalf("env over %q: %+v %v", y, c, err)
		}
	}

	t.Setenv(ClusterReplicationEnv, "false")
	if c, err := Parse([]byte("cluster: {replication: true}\n")); err != nil || c.Cluster.Replication {
		t.Fatalf("env false: %+v %v", c, err)
	}

	t.Setenv(ClusterReplicationEnv, "yes")
	if _, err := Parse([]byte("{}\n")); err == nil || !strings.Contains(err.Error(), ClusterReplicationEnv) {
		t.Fatalf("bad bool: %v", err)
	}

	t.Setenv(ClusterReplicationEnv, "1")
	t.Setenv(ClusterListenEnv, ":8081")
	if _, err := Parse([]byte("{}\n")); err == nil || !strings.Contains(err.Error(), "cluster.listen must differ") {
		t.Fatalf("env listen on listen: %v", err)
	}

	// Unset (empty) variables leave the file alone.
	t.Setenv(ClusterReplicationEnv, "")
	t.Setenv(ClusterListenEnv, "")
	if c, err := Parse([]byte("cluster: {replication: true, listen: \":9200\"}\n")); err != nil || !c.Cluster.Replication || c.Cluster.Listen != ":9200" {
		t.Fatalf("unset: %+v %v", c, err)
	}
}

// recovery.atStart, and RecoveryAtStartEnv over it, as for the cluster
// variables: false unless set, and the variable wins either way.
func TestRecoveryAtStart(t *testing.T) {
	t.Setenv(RecoveryAtStartEnv, "")
	if c, err := Parse([]byte("{}\n")); err != nil || c.Recovery.AtStart {
		t.Fatalf("default: %+v %v", c.Recovery, err)
	}
	if c, err := Parse([]byte("recovery: {atStart: true}\n")); err != nil || !c.Recovery.AtStart {
		t.Fatalf("file: %+v %v", c.Recovery, err)
	}
	t.Setenv(RecoveryAtStartEnv, "true")
	if c, err := Parse([]byte("{}\n")); err != nil || !c.Recovery.AtStart {
		t.Fatalf("env true: %+v %v", c.Recovery, err)
	}
	t.Setenv(RecoveryAtStartEnv, "false")
	if c, err := Parse([]byte("recovery: {atStart: true}\n")); err != nil || c.Recovery.AtStart {
		t.Fatalf("env false over the file: %+v %v", c.Recovery, err)
	}
	t.Setenv(RecoveryAtStartEnv, "maybe")
	if _, err := Parse([]byte("{}\n")); err == nil || !strings.Contains(err.Error(), RecoveryAtStartEnv) {
		t.Fatalf("bad bool: %v", err)
	}
}

// A key that was saved and no longer signs (it expired) is refused when a
// definition is saved, but does not make the stored list invalid: the app
// still starts.
func TestStoredUnusableSigningKey(t *testing.T) {
	key, err := os.ReadFile("../pgp/testdata/ed25519-expired.asc")
	if err != nil {
		t.Fatal(err)
	}
	r := Repository{Name: "a", Format: "apt", Type: "hosted", Distribution: "stable", Component: "main", SigningKey: string(key)}
	if err := ValidateDefinition(r); err == nil || !strings.Contains(err.Error(), "signingKey: the key has expired") {
		t.Fatalf("saving an expired key: %v", err)
	}
	if err := ValidateRepositories([]Repository{r}); err != nil {
		t.Fatalf("stored expired key: %v", err)
	}
}

func TestValidateHostedFirewall(t *testing.T) {
	central := Repository{Name: "central", Format: "maven", Type: "proxy", Remote: "https://x.example/"}
	npmProxy := Repository{Name: "npm-proxy", Format: "npm", Type: "proxy", Remote: "https://x.example/"}
	hosted2 := Repository{Name: "maven-hosted2", Format: "maven", Type: "hosted"}
	hosted := func(format string, f Firewall) Repository {
		return Repository{Name: "h", Format: format, Type: "hosted", Firewall: &f}
	}
	permissive := func(f Firewall) Repository {
		r := hosted("maven", f)
		r.LayoutPolicy = "permissive"
		return r
	}
	long := strings.Repeat("a", MaxFirewallEntryLen+1)
	cases := map[string]struct {
		r    Repository
		want []string // nil: valid
	}{
		"verify":                 {hosted("maven", Firewall{Enabled: true, Verify: true, VerifyAgainst: "central"}), nil},
		"namespaces":             {hosted("maven", Firewall{Enabled: true, Namespaces: []string{`^com\.example\.`}}), nil},
		"audit mode":             {hosted("maven", Firewall{Enabled: true, Mode: "audit"}), nil},
		"enforce mode on proxy":  {Repository{Name: "h", Format: "npm", Type: "proxy", Remote: "https://x.example/", Firewall: &Firewall{Enabled: true, Mode: "enforce"}}, nil},
		"empty on raw hosted":    {hosted("raw", Firewall{}), nil},
		"verify and namespaces":  {hosted("maven", Firewall{Verify: true, Namespaces: []string{"^a"}}), []string{`"verify"`, `"namespaces"`}},
		"raw":                    {hosted("raw", Firewall{Enabled: true}), []string{"no vulnerability data"}},
		"verify go":              {hosted("go", Firewall{Verify: true}), []string{"verify"}},
		"verifyAgainst npm":      {hosted("maven", Firewall{VerifyAgainst: "npm-proxy"}), []string{"verifyAgainst"}},
		"verifyAgainst hosted":   {hosted("maven", Firewall{VerifyAgainst: "maven-hosted2"}), []string{"verifyAgainst"}},
		"verifyAgainst unknown":  {hosted("maven", Firewall{Enabled: true, VerifyAgainst: "nope"}), []string{"verifyAgainst"}},
		"mode":                   {hosted("maven", Firewall{Mode: "block"}), []string{"mode"}},
		"bad namespace":          {hosted("maven", Firewall{Namespaces: []string{"("}}), []string{"namespaces", "regular expression"}},
		"empty namespace":        {hosted("maven", Firewall{Namespaces: []string{""}}), []string{"namespaces"}},
		"long namespace":         {hosted("maven", Firewall{Namespaces: []string{long}}), []string{"namespaces"}},
		"too many namespaces":    {hosted("maven", Firewall{Namespaces: slices.Repeat([]string{"a"}, MaxFirewallAllowList+1)}), []string{"namespaces"}},
		"verify on proxy":        {Repository{Name: "h", Format: "maven", Type: "proxy", Remote: "https://x.example/", Firewall: &Firewall{Enabled: true, Verify: true}}, []string{"only valid for hosted"}},
		"namespaces on proxy":    {Repository{Name: "h", Format: "maven", Type: "proxy", Remote: "https://x.example/", Firewall: &Firewall{Namespaces: []string{"a"}}}, []string{"only valid for hosted"}},
		"group":                  {Repository{Name: "h", Format: "maven", Type: "group", Members: []string{"central"}, Firewall: &Firewall{Enabled: true}}, []string{"firewall is only valid for proxy and hosted repositories"}},
		"permissive verify":      {permissive(Firewall{Enabled: true, Verify: true}), []string{`layoutPolicy "permissive"`}},
		"permissive namespaces":  {permissive(Firewall{Enabled: true, Namespaces: []string{"^a"}}), []string{`layoutPolicy "permissive"`}},
		"permissive OSV only":    {permissive(Firewall{Enabled: true}), nil},
		"group with only a mode": {Repository{Name: "h", Format: "maven", Type: "group", Members: []string{"central"}, Firewall: &Firewall{Mode: "audit"}}, []string{"only valid for proxy and hosted"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			list := []Repository{central, npmProxy, hosted2, tc.r}
			err := errors.Join(ValidateDefinition(tc.r), ValidateRepositories(list))
			if tc.want == nil && err != nil {
				t.Fatalf("want no error, got %v", err)
			}
			for _, w := range tc.want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Fatalf("want error containing %q, got %v", w, err)
				}
			}
		})
	}
	if (&Firewall{}).Audit() || (&Firewall{Mode: "enforce"}).Audit() || !(&Firewall{Mode: "audit"}).Audit() {
		t.Fatal("Audit")
	}
}
