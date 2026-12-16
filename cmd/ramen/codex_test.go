package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSelectCodex(t *testing.T) {
	dir := t.TempDir()
	cli := func(version string) string {
		path := filepath.Join(dir, version)
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho codex-cli "+version+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	old, newer, missing := cli("0.99.0"), cli("0.177.4"), filepath.Join(dir, "missing")
	for _, tc := range []struct{ override, path, bundle, want string }{
		{"", old, newer, newer}, {"", newer, old, newer}, {old, old, newer, old},
		{"", missing, newer, newer}, {"", old, missing, old}, {missing, old, newer, ""},
	} {
		if got := selectCodex(tc.override, tc.path, tc.bundle); got != tc.want {
			t.Errorf("selectCodex(%+v) = %q", tc, got)
		}
	}
}
