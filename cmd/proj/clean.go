package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type podImages struct {
	Items []struct {
		Spec struct {
			Containers          []containerImage `json:"containers"`
			InitContainers      []containerImage `json:"initContainers"`
			EphemeralContainers []containerImage `json:"ephemeralContainers"`
		} `json:"spec"`
	} `json:"items"`
}

type containerImage struct {
	Image string `json:"image"`
}

type criContainer struct {
	ImageRef string `json:"imageRef"`
}

type criImage struct {
	ID          string   `json:"id"`
	RepoTags    []string `json:"repoTags"`
	RepoDigests []string `json:"repoDigests"`
}

type registryImage struct {
	Ref string `json:"ref"`
	Tag string `json:"tag"`
}

// protectedImages retains references from Helm values, Pod specs, and the
// container runtime. Resolve runtime IDs to their tag and digest aliases so
// a container's image is protected under every known reference.
func protectedImages(values imageValues, pods podImages, containers []criContainer, images []criImage) map[string]bool {
	protected := make(map[string]bool)
	for _, reference := range values.Images {
		protected[reference] = true
	}
	for _, pod := range pods.Items {
		for _, group := range [][]containerImage{
			pod.Spec.Containers,
			pod.Spec.InitContainers,
			pod.Spec.EphemeralContainers,
		} {
			for _, container := range group {
				protected[container.Image] = true
			}
		}
	}
	for _, container := range containers {
		protected[container.ImageRef] = true
		for _, image := range images {
			if image.ID == container.ImageRef || slices.Contains(image.RepoTags, container.ImageRef) || slices.Contains(
				image.RepoDigests,
				container.ImageRef,
			) {
				for _, reference := range append(slices.Clone(image.RepoTags), image.RepoDigests...) {
					protected[reference] = true
				}
			}
		}
	}
	return protected
}

// obsoleteImages selects unused project manifests and node image IDs.
// It protects images already pushed from the current bundle even if a
// later push failed.
func obsoleteImages(
	protected map[string]bool,
	sources map[string]imageSource,
	registry []registryImage,
	images []criImage,
) (
	[]registryImage,
	[]string,
) {
	currentTags := make(map[string]bool)
	for _, source := range sources {
		currentTags[source.Tag] = true
	}
	for _, image := range registry {
		if currentTags[image.Tag] {
			protected[image.Ref] = true
		}
	}
	var obsolete []registryImage
	seen := make(map[string]bool)
	for _, image := range registry {
		if !protected[image.Ref] && !seen[image.Ref] {
			obsolete = append(obsolete, image)
			seen[image.Ref] = true
		}
	}
	slices.SortFunc(obsolete, func(a, b registryImage) int { return strings.Compare(a.Ref, b.Ref) })
	var nodeIDs []string
	for _, image := range images {
		// Removing by ID removes all its aliases. Every alias must belong to
		// this repo and be unprotected before the ID can be removed.
		refs := append(slices.Clone(image.RepoTags), image.RepoDigests...)
		if len(refs) == 0 || protected[image.ID] {
			continue
		}
		eligible := true
		for _, reference := range refs {
			if !strings.HasPrefix(reference, "localhost:5001/webshot/") || protected[reference] {
				eligible = false
				break
			}
		}
		if eligible {
			nodeIDs = append(nodeIDs, image.ID)
		}
	}
	slices.Sort(nodeIDs)
	return obsolete, slices.Compact(nodeIDs)
}

// cleanImages holds the registry lock from inventory through cleanup.
// Preview mode reports the same candidates without removing images.
func cleanImages(ctx context.Context, root, policy string, apply bool) error {
	if _, err := localSkopeo(policy); err != nil {
		return err
	}
	lock, err := lockFile(ctx, filepath.Join(root, "build/dev/registry.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	work := filepath.Join(root, "build/dev/cleanup")
	if err := os.MkdirAll(work, 0700); err != nil {
		return err
	}
	kubeContext, err := modeContext(root, "dev")
	if err != nil {
		return err
	}
	vm, err := newVM(root)
	if err != nil {
		return err
	}
	var pods podImages
	data, err := output(ctx, root, "kubectl", "--context", kubeContext, "get", "pods", "-A", "-o", "json")
	if err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(work, "pods.json"), data, 0600); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &pods); err != nil {
		return err
	}
	if pods.Items == nil {
		return fmt.Errorf("kubectl returned no Pod inventory")
	}
	var containers struct {
		Containers []criContainer `json:"containers"`
	}
	var images struct {
		Images []criImage `json:"images"`
	}
	for _, inventory := range []struct {
		name   string
		args   []string
		target any
	}{
		{name: "containers.json", args: []string{"ps", "-a", "-o", "json"}, target: &containers},
		{name: "node-images.json", args: []string{"images", "-o", "json"}, target: &images},
	} {
		var stdout, stderr bytes.Buffer
		if err := vm.guest(
			ctx,
			&stdout,
			&stderr,
			append([]string{"k3s", "crictl"}, inventory.args...)...,
		); err != nil {
			return fmt.Errorf("%w\n%s", err, &stderr)
		}
		data := stdout.Bytes()
		if err := atomicWrite(filepath.Join(work, inventory.name), data, 0600); err != nil {
			return err
		}
		if err := json.Unmarshal(data, inventory.target); err != nil {
			return err
		}
	}
	var values imageValues
	if err := readJSON(filepath.Join(root, "build/dev/images.yaml"), &values); err != nil {
		return err
	}
	if len(values.Images) == 0 || containers.Containers == nil || images.Images == nil {
		return fmt.Errorf("cleanup requires Helm values and complete node inventories")
	}
	sources, err := imageSources(root)
	if err != nil {
		return err
	}
	protected := protectedImages(values, pods, containers.Containers, images.Images)
	if err := writeJSON(filepath.Join(work, "protected.json"), sortedSet(protected)); err != nil {
		return err
	}
	var registry []registryImage
	for _, name := range sourceNames(sources) {
		data, status, err := httpGet(ctx, "http://localhost:5001/v2/webshot/"+name+"/tags/list", nil)
		if err != nil {
			return err
		}
		if status != 200 {
			return fmt.Errorf("registry tags for %s returned HTTP %d", name, status)
		}
		var tags struct {
			Tags []string `json:"tags"`
		}
		if err := json.Unmarshal(data, &tags); err != nil {
			return err
		}
		slices.Sort(tags.Tags)
		for _, tag := range tags.Tags {
			if tag == "" || strings.ContainsAny(tag, "/@\n\r") {
				return fmt.Errorf("invalid registry tag for %s", name)
			}
			digest, err := inspectDigest(ctx, root, policy, "localhost:5001/webshot/"+name+":"+tag)
			if err != nil {
				return err
			}
			registry = append(
				registry,
				registryImage{Ref: "localhost:5001/webshot/" + name + "@" + digest, Tag: tag},
			)
		}
	}
	if err := writeJSON(filepath.Join(work, "registry.json"), registry); err != nil {
		return err
	}
	obsolete, nodeIDs := obsoleteImages(protected, sources, registry, images.Images)
	if err := writeJSON(filepath.Join(work, "node-protected.json"), sortedSet(protected)); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(work, "obsolete.json"), obsolete); err != nil {
		return err
	}
	var nodeText strings.Builder
	for _, id := range nodeIDs {
		nodeText.WriteString(id)
		nodeText.WriteByte('\n')
	}
	if err := atomicWrite(filepath.Join(work, "node-obsolete.txt"), []byte(nodeText.String()), 0600); err != nil {
		return err
	}
	for _, image := range obsolete {
		fmt.Println(image.Ref)
	}
	fmt.Print(nodeText.String())
	if !apply {
		fmt.Println("Preview only. Run proj:devCleanApply to remove the listed images.")
		return nil
	}
	for _, image := range obsolete {
		args, err := localSkopeo(policy, "delete", "--tls-verify=false", "docker://"+image.Ref)
		if err != nil {
			return err
		}
		if err := execute(ctx, root, args...); err != nil {
			return err
		}
	}
	for _, id := range nodeIDs {
		if err := vm.guest(ctx, os.Stdout, os.Stderr, "k3s", "crictl", "rmi", id); err != nil {
			return err
		}
	}
	return registryGC(ctx, vm)
}

func sortedSet(set map[string]bool) []string {
	values := make([]string, 0, len(set))
	for value := range set {
		values = append(values, value)
	}
	slices.Sort(values)
	return values
}

// registryGC stops the guest registry before collecting unused layers. It
// restores the registry with a fresh deadline even if collection fails.
func registryGC(ctx context.Context, vm *devVM) (err error) {
	defer func() {
		restore, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		if startErr := vm.guest(
			restore,
			os.Stdout,
			os.Stderr,
			"systemctl",
			"start",
			"docker-registry.service",
		); startErr != nil {
			err = errors.Join(err, startErr)
		} else {
			err = errors.Join(err, registryReady(restore))
		}
	}()
	if err := vm.guest(ctx, os.Stdout, os.Stderr, "systemctl", "stop", "docker-registry.service"); err != nil {
		return err
	}
	return vm.guest(ctx, os.Stdout, os.Stderr, "systemctl", "start", "docker-registry-garbage-collect.service")
}
