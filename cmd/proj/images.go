package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var imagePattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
var tagPattern = regexp.MustCompile(`^[a-z0-9]{32}$`)

type imageSource struct {
	Archive string `json:"archive"`
	Tag     string `json:"tag"`
}

type imageValues struct {
	Images map[string]string `json:"images"`
}

func imageSources(root string) (map[string]imageSource, error) {
	var sources map[string]imageSource
	if err := readJSON(filepath.Join(root, "build/images/bundle/sources.json"), &sources); err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("the image bundle has no sources")
	}
	for name, source := range sources {
		if !imagePattern.MatchString(name) || !tagPattern.MatchString(source.Tag) || !filepath.IsAbs(source.Archive) {
			return nil, fmt.Errorf("invalid source for image %q", name)
		}
	}
	return sources, nil
}

func sourceNames(sources map[string]imageSource) []string {
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func readDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(data))
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("invalid digest in %s", path)
	}
	return digest, nil
}

func localSkopeo(policy string, args ...string) ([]string, error) {
	if !filepath.IsAbs(policy) {
		return nil, fmt.Errorf("an absolute pinned Skopeo policy is required")
	}
	return append(
		[]string{"skopeo", "--registries-conf", "deploy/registry/registries.conf", "--policy", policy},
		args...,
	), nil
}

func inspectDigest(ctx context.Context, root, policy, reference string) (string, error) {
	args, err := localSkopeo(
		policy,
		"inspect",
		"--no-tags",
		"--tls-verify=false",
		"--format",
		"{{.Digest}}",
		"docker://"+reference,
	)
	if err != nil {
		return "", err
	}
	data, err := output(ctx, root, args...)
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(data))
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("invalid registry digest for %s", reference)
	}
	return digest, nil
}

// publishImage records the registry digest for one image in the current dev
// bundle. The registry lock keeps the bundle and cleanup inventory stable.
func publishImage(ctx context.Context, root, name, policy string) error {
	if _, err := localSkopeo(policy); err != nil {
		return err
	}
	lock, err := lockFile(ctx, filepath.Join(root, "build/dev/registry.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	sources, err := imageSources(root)
	if err != nil {
		return err
	}
	source, ok := sources[name]
	if !ok {
		return fmt.Errorf("unknown bundle image %q", name)
	}
	reference := "localhost:5001/webshot/" + name + ":" + source.Tag
	dir := filepath.Join(root, "build/dev/published")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	publication := filepath.Join(dir, name+"-"+source.Tag+".digest")
	recorded, err := readDigest(publication)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	headers := http.Header{"Accept": {"application/vnd.docker.distribution.manifest.v2+json,application/vnd.oci.image.manifest.v1+json"}}
	_, status, err := httpGet(
		ctx,
		"http://localhost:5001/v2/webshot/"+name+"/manifests/"+source.Tag,
		headers,
	)
	if err != nil {
		return err
	}
	var digest string
	// Reuse the registry manifest only if its digest matches the recorded
	// digest. If either is missing, push the image from the bundle.
	switch {
	case status == 200 && recorded != "":
		digest, err = inspectDigest(ctx, root, policy, reference)
	case status == 200 || status == 404:
		pending := filepath.Join(dir, name+".pending")
		args, argsErr := localSkopeo(policy, "copy", "--dest-tls-verify=false", "--dest-precompute-digests", "--digestfile", pending,
			"docker-archive:"+source.Archive, "docker://"+reference)
		if argsErr != nil {
			return argsErr
		}
		if err := execute(ctx, root, args...); err != nil {
			return err
		}
		digest, err = readDigest(pending)
		if err == nil {
			err = removeFile(pending)
		}
	default:
		return fmt.Errorf("registry returned HTTP %d for %s", status, reference)
	}
	if err != nil {
		return err
	}
	if recorded != "" && recorded != digest {
		return fmt.Errorf("registry digest differs from the recorded digest for %s", reference)
	}
	data := []byte(digest + "\n")
	if err := atomicWrite(publication, data, 0600); err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, name+".digest"), data, 0600)
}

// writeImageValues publishes the Helm values atomically after every current
// bundle image has a matching recorded digest.
func writeImageValues(ctx context.Context, root string) error {
	lock, err := lockFile(ctx, filepath.Join(root, "build/dev/registry.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	sources, err := imageSources(root)
	if err != nil {
		return err
	}
	values := imageValues{Images: make(map[string]string, len(sources))}
	for _, name := range sourceNames(sources) {
		dir := filepath.Join(root, "build/dev/published")
		digest, err := readDigest(filepath.Join(dir, name+".digest"))
		if err != nil {
			return err
		}
		recorded, err := readDigest(filepath.Join(dir, name+"-"+sources[name].Tag+".digest"))
		if err != nil {
			return err
		}
		if digest != recorded {
			return fmt.Errorf("image %s was not published from the current bundle", name)
		}
		values.Images[name] = "localhost:5001/webshot/" + name + "@" + digest
	}
	return writeJSON(filepath.Join(root, "build/dev/images.yaml"), values)
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// publishImages builds one multi-architecture index per image from the two
// native bundles, then writes Helm values referencing the verified indexes.
func publishImages(ctx context.Context, args []string) error {
	const usage = "usage: go run ./cmd/proj publish-images AMD64_BUNDLE ARM64_BUNDLE REGISTRY_PREFIX OUTPUT_VALUES"
	args, err := parsePositionals("publish-images", usage, args)
	if err != nil {
		return err
	}
	if len(args) != 4 {
		return errors.New(usage)
	}
	root, err := repoRoot()
	if err != nil {
		return err
	}
	names := []string{
		"webshotd",
		"captured",
		"egressd",
		"migrate",
		"verify-isolation",
		"prepare-node",
		"s3-credential-writer",
	}
	architectures := []string{"amd64", "arm64"}
	// Validate every native archive before the first registry write.
	for i, arch := range architectures {
		for _, name := range names {
			archive := filepath.Join(args[i], name+".tar.gz")
			data, err := output(ctx, root, "skopeo", "inspect", "--config", "docker-archive:"+archive)
			if err != nil {
				return err
			}
			var config struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			}
			if err := json.Unmarshal(data, &config); err != nil {
				return err
			}
			if config.OS != "linux" || config.Architecture != arch {
				return fmt.Errorf("%s must be a linux/%s archive", archive, arch)
			}
		}
	}
	prefix := strings.TrimRight(args[2], "/")
	if prefix == "" {
		return fmt.Errorf("registry prefix is required")
	}
	if err := os.MkdirAll(filepath.Dir(args[3]), 0700); err != nil {
		return err
	}
	work, err := os.MkdirTemp(filepath.Dir(args[3]), ".webshot-publication.")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	values := imageValues{Images: make(map[string]string, len(names))}
	for _, name := range names {
		digests := make([]string, 0, len(architectures))
		indexArgs := []string{"crane", "index", "append"}
		for i, arch := range architectures {
			archive := filepath.Join(args[i], name+".tar.gz")
			hash, err := hashFile(archive)
			if err != nil {
				return err
			}
			target := prefix + "/" + name + ":" + arch + "-" + hash
			path := filepath.Join(work, "native.digest")
			if err := execute(
				ctx,
				root,
				"skopeo",
				"copy",
				"--digestfile",
				path,
				"docker-archive:"+archive,
				"docker://"+target,
			); err != nil {
				return err
			}
			digest, err := readDigest(path)
			if err != nil {
				return err
			}
			digests = append(digests, digest)
			indexArgs = append(indexArgs, "-m", prefix+"/"+name+"@"+digest)
		}
		hash := sha256.Sum256([]byte(strings.Join(digests, "\n") + "\n"))
		target := prefix + "/" + name + ":multi-" + hex.EncodeToString(hash[:])
		if err := execute(ctx, root, append(indexArgs, "-t", target)...); err != nil {
			return err
		}
		data, err := output(ctx, root, "crane", "digest", target)
		if err != nil {
			return err
		}
		digest := strings.TrimSpace(string(data))
		if !digestPattern.MatchString(digest) {
			return fmt.Errorf("invalid index digest for %s", target)
		}
		reference := prefix + "/" + name + "@" + digest
		data, err = output(ctx, root, "crane", "manifest", reference)
		if err != nil {
			return err
		}
		if err := validateIndex(data, digests); err != nil {
			return fmt.Errorf("%s: %w", reference, err)
		}
		values.Images[name] = reference
	}
	return writeJSON(args[3], values)
}

// validateIndex confirms that each native registry digest appears under the
// intended platform before its index can be used in Helm values.
func validateIndex(data []byte, digests []string) error {
	var index struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return err
	}
	if len(index.Manifests) != 2 || len(digests) != 2 {
		return fmt.Errorf("index must contain exactly two native manifests")
	}
	for i, arch := range []string{"amd64", "arm64"} {
		found := false
		for _, manifest := range index.Manifests {
			if manifest.Platform.OS == "linux" && manifest.Platform.Architecture == arch && manifest.Digest == digests[i] {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("index has no matching linux/%s manifest", arch)
		}
	}
	return nil
}
