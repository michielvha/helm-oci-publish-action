package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRejectsChangedArchive(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "bundle")
	if err := os.Mkdir(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "demo-1.2.3.tgz"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := prepare(t.Context(), config{
		workspace: root, bundle: "bundle", registry: "ghcr.io/vhco-pro/charts",
		tagRef: "refs/tags/v1.2.3", checksum: strings.Repeat("a", 64),
	})
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("changed archive must fail checksum verification, got %v", err)
	}
}

func TestRejectsNonReleaseRef(t *testing.T) {
	for _, ref := range []string{"refs/heads/main", "refs/tags/v1.2.3-rc.1", "refs/tags/01.2.3"} {
		if _, err := prepare(t.Context(), config{tagRef: ref}); err == nil || !strings.Contains(err.Error(), "stable release tag") {
			t.Errorf("%s was accepted or returned the wrong error: %v", ref, err)
		}
	}
}
