package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestACPNoUsageProbeUsesWireQuotaOnly guards the Claude setup: with
// NoUsageProbe the provider must never run an out-of-band probe (no CLI
// spawn, no credential read) and must report only what the adapter pushes.
func TestACPNoUsageProbeUsesWireQuotaOnly(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "probed")
	bin := filepath.Join(dir, "fake-adapter")
	script := "#!/bin/sh\ntouch " + marker + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	prov := NewACP(ACPConfig{Name: "claude", Binary: bin, WorkDir: dir, NoUsageProbe: true})
	defer prov.Close()

	if prov.cfg.UsageProbe != nil || prov.cfg.QuotaProbe != nil {
		t.Fatal("NoUsageProbe must leave both probes unset")
	}
	info, err := prov.Quota(context.Background())
	if err != nil || info != nil {
		t.Fatalf("Quota before any wire update = %+v, %v; want nil, nil", info, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("out-of-band probe ran the adapter binary (stat err %v)", err)
	}

	prov.handleAuthStatus(json.RawMessage(`{"authStatus":{"kind":"account","label":"Claude Pro"}}`))
	prov.handleQuotaStatus(json.RawMessage(`{"pools":[{"poolId":"plan","state":"available","meters":[
		{"meterId":"five_hour","label":"5-hour limit","usedPercent":18.9,"resetsAt":"2099-01-01T00:00:00Z","status":"ok"}]}]}`))

	info, err = prov.Quota(context.Background())
	if err != nil || info == nil {
		t.Fatalf("Quota after wire update = %+v, %v", info, err)
	}
	if info.Plan != "Claude Pro" || len(info.Windows) != 1 || info.Windows[0].Label != "5-hour limit" {
		t.Fatalf("Quota after wire update = %+v; want Claude Pro with one 5-hour window", info)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("out-of-band probe ran the adapter binary (stat err %v)", err)
	}
}
