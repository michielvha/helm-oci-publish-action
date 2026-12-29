package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

var (
	stableRef    = regexp.MustCompile(`^refs/tags/v?((0|[1-9][0-9]*)(\.(0|[1-9][0-9]*)){2})$`)
	registryRoot = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(?::[0-9]{1,5})?(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+$`)
	namePattern  = regexp.MustCompile(`^[a-z0-9]+(?:[._-]+[a-z0-9]+)*$`)
	sumPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	workflowRef  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/\.github/workflows/[^@\s]+@(?:refs/\S+|[0-9a-f]{40})$`)
	sourceRepo   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	sourceSHA    = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type config struct {
	workspace, temporary, bundle, checksum string
	registry, username, token              string
	tagRef, repository, commit, jobRef     string
	provenance                             string
}

type chart struct {
	archive, sum, name, version string
}

func main() {
	cfg := config{
		workspace: os.Getenv("GITHUB_WORKSPACE"), temporary: os.Getenv("RUNNER_TEMP"),
		bundle: os.Getenv("BUNDLE"), checksum: os.Getenv("EXPECTED_SHA256"),
		registry: os.Getenv("REGISTRY"), username: os.Getenv("REGISTRY_USERNAME"), token: os.Getenv("REGISTRY_TOKEN"),
		tagRef: os.Getenv("GITHUB_REF"), repository: os.Getenv("GITHUB_REPOSITORY"),
		commit: os.Getenv("GITHUB_SHA"), jobRef: os.Getenv("SIGNING_WORKFLOW_REF"),
		provenance: os.Getenv("GITHUB_PROVENANCE"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := run(ctx, cfg, os.Getenv("GITHUB_OUTPUT"), os.Getenv("GITHUB_TOKEN"), os.Getenv("GITHUB_ACTOR")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, output, githubToken, actor string) error {
	if output == "" {
		return errors.New("GITHUB_OUTPUT is required")
	}
	if cfg.provenance != "true" && cfg.provenance != "false" {
		return errors.New("github-provenance must be true or false")
	}
	if cfg.registry == "" {
		owner, _, _ := strings.Cut(cfg.repository, "/")
		cfg.registry = "ghcr.io/" + strings.ToLower(owner) + "/charts"
	}
	candidate, err := prepare(ctx, cfg)
	if err != nil {
		return err
	}
	if !workflowRef.MatchString(cfg.jobRef) || !sourceRepo.MatchString(cfg.repository) || !sourceSHA.MatchString(cfg.commit) {
		return errors.New("the GitHub signing workflow, source repository and source commit are required")
	}
	if cfg.token == "" && strings.HasPrefix(cfg.registry, "ghcr.io/") {
		cfg.token = githubToken
	}
	if cfg.username == "" {
		cfg.username = actor
	}
	r, err := newRegistry(cfg.temporary)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(r.auth) }()
	if err := r.login(ctx, cfg); err != nil {
		return err
	}
	repository := cfg.registry + "/" + candidate.name
	published, err := r.push(ctx, cfg.registry, candidate)
	if err != nil {
		return err
	}
	if err := r.sign(ctx, cfg, repository+"@"+published.digest, published.reused); err != nil {
		return err
	}
	return writeReleaseOutputs(output, cfg.workspace, candidate, repository, published.digest)
}

func prepare(ctx context.Context, cfg config) (chart, error) {
	match := stableRef.FindStringSubmatch(cfg.tagRef)
	if match == nil {
		return chart{}, errors.New("release requires an exact stable release tag, vX.Y.Z or X.Y.Z")
	}
	if !registryRoot.MatchString(cfg.registry) {
		return chart{}, errors.New("registry must be a host and OCI namespace without oci://")
	}
	if !sumPattern.MatchString(cfg.checksum) {
		return chart{}, errors.New("expected-sha256 must be the 64-character digest from CI")
	}
	if !filepath.IsAbs(cfg.workspace) || !filepath.IsLocal(cfg.bundle) {
		return chart{}, errors.New("bundle must be relative to the checkout")
	}
	workspace, err := filepath.EvalSymlinks(cfg.workspace)
	if err != nil {
		return chart{}, err
	}
	bundle, err := filepath.EvalSymlinks(filepath.Join(workspace, cfg.bundle))
	if err != nil {
		return chart{}, err
	}
	relative, err := filepath.Rel(workspace, bundle)
	if err != nil || !filepath.IsLocal(relative) {
		return chart{}, errors.New("bundle leaves the checkout")
	}
	files, err := filepath.Glob(filepath.Join(bundle, "*.tgz"))
	if err != nil || len(files) != 1 {
		return chart{}, errors.New("bundle must contain exactly one Helm archive")
	}
	info, err := os.Lstat(files[0])
	if err != nil || !info.Mode().IsRegular() {
		return chart{}, errors.New("Helm archive must be a regular file")
	}
	sum, err := digestFile(files[0])
	if err != nil {
		return chart{}, err
	}
	if sum != cfg.checksum {
		return chart{}, fmt.Errorf("archive checksum %s differs from CI checksum %s", sum, cfg.checksum)
	}
	manifest, err := command(ctx, nil, "", "helm", "show", "chart", files[0])
	if err != nil {
		return chart{}, err
	}
	var infoYaml struct{ Name, Version string }
	if err := yaml.Unmarshal(manifest, &infoYaml); err != nil {
		return chart{}, fmt.Errorf("read archive Chart.yaml: %w", err)
	}
	if infoYaml.Version != match[1] {
		return chart{}, fmt.Errorf("archive version %q differs from tag version %q", infoYaml.Version, match[1])
	}
	if !namePattern.MatchString(infoYaml.Name) || filepath.Base(files[0]) != infoYaml.Name+"-"+infoYaml.Version+".tgz" {
		return chart{}, errors.New("archive name must match the chart name and version")
	}
	return chart{archive: files[0], sum: sum, name: infoYaml.Name, version: infoYaml.Version}, nil
}

func digestFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func command(ctx context.Context, env []string, stdin, tool string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains([]string{"REGISTRY_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"}, name)
	}), env...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", tool, args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func writeReleaseOutputs(output, workspace string, candidate chart, repository, digest string) error {
	// Release metadata is written outside the incoming bundle.
	dir, err := os.MkdirTemp(workspace, ".helm-release-")
	if err != nil {
		return err
	}
	ref := repository + "@" + digest
	digestPath := filepath.Join(dir, "digest.txt")
	checksumPath := filepath.Join(dir, "release-checksums.txt")
	if err := os.WriteFile(digestPath, []byte(ref+"\n"), 0o600); err != nil {
		return err
	}
	checksums := fmt.Sprintf("%s  %s\n%x  digest.txt\n", candidate.sum, filepath.Base(candidate.archive), sha256.Sum256([]byte(ref+"\n")))
	if err := os.WriteFile(checksumPath, []byte(checksums), 0o600); err != nil {
		return err
	}
	var releaseFiles []string
	for _, name := range []string{candidate.archive, digestPath, checksumPath} {
		rel, err := filepath.Rel(workspace, name)
		if err != nil || !filepath.IsLocal(rel) {
			return errors.New("release file is outside the checkout")
		}
		releaseFiles = append(releaseFiles, rel)
	}
	file, err := os.OpenFile(output, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(file, "repository=%s\ndigest=%s\nref=%s\narchive=%s\nfiles<<EOF\n%s\nEOF\n",
		repository, digest, ref, releaseFiles[0], strings.Join(releaseFiles, "\n"))
	return errors.Join(err, file.Close())
}
