package benchmark

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"

	"github.com/seriouscoder43/webshot/internal/benchmark/sampler"
)

type Container struct {
	Namespace, Pod, Name, Image, ImageID, Job string
	Restarts                                  int
}

// ReadPods keeps only the fields needed for attribution. The initial ADDED
// events describe existing Pods. Keep IDs after deletion so the first samples
// of a short-lived container can be matched retroactively.
func (w *Workload) ReadPods(in io.Reader) error {
	w.Containers = make(map[string]Container)
	dec := jsontext.NewDecoder(in)
	for {
		var event struct {
			Type   string
			Object struct {
				Metadata struct {
					Namespace, Name string
					Labels          map[string]string
				}
				Status struct {
					ContainerStatuses []struct {
						ContainerID, Name, Image, ImageID string
						RestartCount                      int
						State                             struct{ Running *struct{} }
					}
				}
			}
		}
		if err := json.UnmarshalDecode(dec, &event, json.MatchCaseInsensitiveNames(true)); err != nil {
			return err
		}
		if event.Type == "ERROR" {
			return fmt.Errorf("Kubernetes Pod watch failed")
		}
		m := event.Object.Metadata
		switch m.Namespace {
		case "webshot", "webshot-capture", "webshot-observability", "webshot-node-preparation", "webshot-probe", "webshot-infra":
		default:
			continue
		}
		for _, c := range event.Object.Status.ContainerStatuses {
			if c.ContainerID == "" || (event.Type == "ADDED" && c.State.Running == nil) {
				continue
			}
			id, ok := strings.CutPrefix(c.ContainerID, "containerd://")
			if !ok || id == "" {
				return fmt.Errorf("unexpected container ID for %s", m.Name)
			}
			w.Containers[id] = Container{
				Namespace: m.Namespace, Pod: m.Name, Name: c.Name, Image: c.Image, ImageID: c.ImageID,
				Job: m.Labels["webshot-job"], Restarts: c.RestartCount,
			}
		}
	}
}

func (w *Workload) ReadSamples(in io.Reader, ready chan<- struct{}) error {
	dec := jsontext.NewDecoder(in)
	for {
		var f sampler.Frame
		if err := json.UnmarshalDecode(dec, &f); err != nil {
			return err
		}
		if f.At.IsZero() || len(f.Containers) == 0 || (len(w.Frames) > 0 && (f.ElapsedNanos <= 0 || !f.At.After(w.Frames[len(w.Frames)-1].At))) {
			return fmt.Errorf("invalid sampler frame at %v", f.At)
		}
		w.Frames = append(w.Frames, f)
		if len(w.Frames) == 1 {
			close(ready)
		}
	}
}

// Filter after both streams have stopped. Omit sandbox containers and all
// unrelated workloads from saved artifacts.
func (w *Workload) Filter() error {
	seen := map[string]bool{}
	for _, frame := range w.Frames {
		for id := range frame.Containers {
			c, ok := w.Containers[id]
			if !ok {
				delete(frame.Containers, id)
				continue
			}
			seen[c.Name] = true
		}
	}
	for _, name := range []string{"webshotd", "egressd", "postgres", "seaweedfs", "fixtures", "s3-credential-writer", "verify", "prepare", "lgtm", "opentelemetry-collector"} {
		if !seen[name] {
			return fmt.Errorf("no resource samples for %s", name)
		}
	}
	return nil
}
