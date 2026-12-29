package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryRoundTrip(t *testing.T) {
	if os.Getenv("HELM_TEST_OCI") != "1" {
		t.Skip("set HELM_TEST_OCI=1 to run against a disposable TLS registry")
	}
	root := testRegistry(t)
	workspace, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	archive := os.Getenv("HELM_TEST_ARCHIVE")
	if archive == "" {
		t.Fatal("HELM_TEST_ARCHIVE must point to the output of Helm CI")
	}
	want := os.Getenv("HELM_TEST_SHA256")
	if want == "" {
		t.Fatal("HELM_TEST_SHA256 must come from Helm CI")
	}
	input := t.TempDir()
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(input, filepath.Base(archive))
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	candidate, err := prepare(t.Context(), config{
		workspace: filepath.Dir(input), bundle: filepath.Base(input), registry: root,
		tagRef: "refs/tags/v1.2.3", checksum: want,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := newRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.push(t.Context(), root, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if first.reused || !digestReference.MatchString(first.digest) {
		t.Fatalf("unexpected first push: %+v", first)
	}
	second, err := r.push(t.Context(), root, candidate)
	if err != nil || !second.reused || second.digest != first.digest {
		t.Fatalf("retries must reuse the digest: %+v, %v", second, err)
	}

	conflict := t.TempDir()
	if _, err := command(t.Context(), nil, "", "helm", "package", filepath.Join(workspace, "examples/test-chart"),
		"--version", "1.2.3", "--app-version", "collision", "--destination", conflict); err != nil {
		t.Fatal(err)
	}
	overwrite := filepath.Join(conflict, filepath.Base(candidate.archive))
	sum, err := digestFile(overwrite)
	if err != nil || sum == candidate.sum {
		t.Fatalf("could not prepare a different archive: %v", err)
	}
	changed := candidate
	changed.archive, changed.sum = overwrite, sum
	if _, err = r.push(t.Context(), root, changed); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("different archive at the existing tag was accepted: %v", err)
	}
	ref := fmt.Sprintf("%s/%s:%s", root, candidate.name, candidate.version)
	digest, exists, err := r.resolve(t.Context(), ref)
	if err != nil || !exists || digest != first.digest {
		t.Fatalf("conflicting retry changed the registry tag: %q, %t, %v", digest, exists, err)
	}
}
