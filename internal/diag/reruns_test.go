package diag

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/firerunnerhq/firerunner/internal/config"
	"github.com/firerunnerhq/firerunner/internal/health"
	"github.com/firerunnerhq/firerunner/internal/provisioner"
)

// doctor warns, and status says, while GitHub will refuse a tenant's re-runs,
// naming the tenant and why; with none refused doctor says nothing.
func TestStatusAndDoctorShowRefusedReruns(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	f := health.File{PID: 1, WrittenAt: now,
		Tiers: []health.Tier{{Name: "acme/small", State: health.Connected, Since: now}},
		Tenants: []health.Tenant{
			{ID: "", Limits: health.Limits{JobDuration: "0s"}},
			{ID: "acme", Limits: health.Limits{JobDuration: "0s"}},
		}}
	write := func() {
		if err := health.Write(filepath.Join(dir, health.FileName), f); err != nil {
			t.Fatal(err)
		}
	}
	write()
	cfg := &config.Config{Firecracker: provisioner.FirecrackerConfig{WorkDir: dir, TapPrefix: "fr", NetBase: 16}}
	check := func() *Check {
		for _, c := range listenerChecks(cfg.Firecracker, now) {
			if c.Name == "tenant-reruns" {
				return &c
			}
		}
		return nil
	}
	if c := check(); c != nil {
		t.Fatalf("doctor with re-runs permitted = %+v", c)
	}

	why := `permanent: the App's installation 7 grants actions: "read", and a re-run needs write`
	f.Tenants[1].RerunRefused = why
	write()
	if c := check(); c == nil || c.Level != levelWarn || !strings.Contains(c.Detail, "acme ("+why+")") {
		t.Fatalf("doctor with re-runs refused = %+v", c)
	}
	var text bytes.Buffer
	if err := Status(cfg, "test", &text, false); err != nil {
		t.Fatal(err)
	}
	if want := "acme: GitHub will REFUSE re-runs of jobs a spot interruption fails: " + why; !strings.Contains(text.String(), want) {
		t.Fatalf("status missing %q\n%s", want, text.String())
	}
}
