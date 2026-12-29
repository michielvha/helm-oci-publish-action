package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const helmLayer = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"

var (
	digestReference = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	missingVersion  = regexp.MustCompile(`(?im)(manifest[ _]unknown|name[ _]unknown|: not found\s*$)`)
)

type registry struct {
	auth string
}

type publication struct {
	digest string
	reused bool
}

func newRegistry(temp string) (registry, error) {
	if !filepath.IsAbs(temp) {
		return registry{}, errors.New("RUNNER_TEMP must be an absolute path")
	}
	dir, err := os.MkdirTemp(temp, "helm-registry-")
	if err != nil {
		return registry{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o600); err != nil {
		return registry{}, errors.Join(err, os.RemoveAll(dir))
	}
	return registry{auth: dir}, nil
}

func (r registry) call(ctx context.Context, stdin, tool string, args ...string) ([]byte, error) {
	env := []string{"DOCKER_CONFIG=" + r.auth, "HELM_REGISTRY_CONFIG=" + filepath.Join(r.auth, "config.json")}
	return command(ctx, env, stdin, tool, args...)
}

func (r registry) login(ctx context.Context, cfg config) error {
	if cfg.token == "" {
		return nil
	}
	if cfg.username == "" {
		return errors.New("registry-username is required with registry-token")
	}
	host, _, _ := strings.Cut(cfg.registry, "/")
	_, err := r.call(ctx, cfg.token, "helm", "registry", "login",
		"--username", cfg.username, "--password-stdin", host)
	return err
}

func (r registry) resolve(ctx context.Context, ref string) (string, bool, error) {
	out, err := r.call(ctx, "", "oras", "resolve", ref)
	if err != nil {
		if missingVersion.MatchString(err.Error()) {
			return "", false, nil
		}
		return "", false, err
	}
	digest := strings.TrimSpace(string(out))
	if !digestReference.MatchString(digest) {
		return "", false, fmt.Errorf("registry returned an invalid digest for %s", ref)
	}
	return digest, true, nil
}

func (r registry) push(ctx context.Context, root string, candidate chart) (publication, error) {
	repository := root + "/" + candidate.name
	ref := repository + ":" + candidate.version
	digest, exists, err := r.resolve(ctx, ref)
	if err != nil {
		return publication{}, err
	}
	if !exists {
		if _, err := r.call(ctx, "", "helm", "push", candidate.archive, "oci://"+root); err != nil {
			return publication{}, err
		}
		var found bool
		digest, found, err = r.resolve(ctx, ref)
		if err != nil {
			return publication{}, err
		}
		if !found {
			return publication{}, fmt.Errorf("registry version %s is missing after the push", ref)
		}
	}
	body, err := r.call(ctx, "", "oras", "manifest", "fetch", repository+"@"+digest)
	if err != nil {
		return publication{}, err
	}
	if err := verifyManifest(body, digest, candidate.sum); err != nil {
		return publication{}, fmt.Errorf("verify %s: %w", ref, err)
	}
	return publication{digest: digest, reused: exists}, nil
}

func verifyManifest(body []byte, digest, archiveSum string) error {
	if actual := fmt.Sprintf("sha256:%x", sha256.Sum256(body)); actual != digest {
		return errors.New("registry manifest bytes do not match the resolved digest")
	}
	var manifest struct {
		Layers []struct{ MediaType, Digest string }
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return err
	}
	layers := 0
	for _, layer := range manifest.Layers {
		if layer.MediaType == helmLayer {
			layers++
			if layer.Digest != "sha256:"+archiveSum {
				return errors.New("published Helm layer does not match the checked chart archive")
			}
		}
	}
	if layers != 1 {
		return fmt.Errorf("expected one Helm chart layer, found %d", layers)
	}
	return nil
}

func (r registry) sign(ctx context.Context, cfg config, ref string, reused bool) error {
	verify := []string{"verify", "--certificate-identity", "https://github.com/" + cfg.jobRef,
		"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
		"--certificate-github-workflow-repository", cfg.repository,
		"--certificate-github-workflow-ref", cfg.tagRef,
		"--certificate-github-workflow-sha", cfg.commit, ref}
	if reused {
		if _, err := r.call(ctx, "", "cosign", verify...); err == nil {
			return nil
		}
	}
	if _, err := r.call(ctx, "", "cosign", "sign", "--yes", ref); err != nil {
		return err
	}
	_, err := r.call(ctx, "", "cosign", verify...)
	return err
}
