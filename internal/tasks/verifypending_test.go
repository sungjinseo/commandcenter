package tasks

import (
	"context"
	"strings"
	"testing"

	"commandcenter/internal/config"
	"commandcenter/internal/meta"
	"commandcenter/internal/vuln"
)

func TestVerifyPendingTask(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.reg.CreateDef(ctx, config.Repository{Name: "verify", Format: "maven", Type: "hosted",
		Firewall: &config.Firewall{Enabled: true, Verify: true}}); err != nil {
		t.Fatal(err)
	}
	// Two pending files; the bundle has one with the same checksum and the
	// other with another.
	for path, official := range map[string]string{"g/a/1/a-1.jar": "same", "g/b/1/b-1.jar": "other"} {
		if err := h.db.PutAsset(ctx, meta.Asset{Repo: "verify", Path: path, BlobSHA256: "sha-" + path, SHA1: "same", CreatedAt: t0, LastModified: t0}); err != nil {
			t.Fatal(err)
		}
		if err := h.db.PutVerdict(ctx, meta.UploadVerdict{Repo: "verify", Path: path, SHA256: "sha-" + path, State: vuln.VerdictPending,
			Reason: vuln.ReasonNoEvidence}); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := h.db.PutUpstreamChecksums(ctx, []meta.UpstreamChecksum{{Format: "maven", Path: path, SHA1: official}}); err != nil {
			t.Fatal(err)
		}
	}
	svc := &vuln.Service{DB: h.db, Repos: h.reg, TempDir: h.dir}
	t.Cleanup(svc.Close)
	h.s.Vuln = svc

	tk := h.create(t, Def{Name: "verify pending", Type: TypeFirewallVerifyPending, Schedule: "hourly:00"})
	out, err := h.s.RunNow(tk.ID, "admin")
	const want = "1 passed, 1 rejected"
	if err != nil || out.Result != ResultOK || !strings.Contains(out.Message, want) {
		t.Fatalf("run: %+v %v", out, err)
	}
	if got := h.get(t, tk.ID); !strings.Contains(got.LastLog, want) {
		t.Fatalf("log: %q", got.LastLog)
	}
}
