package kube

import (
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/store"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	CaptureNodeLabel              = "webshot.io/capture-node"
	IsolationLabel                = "webshot.io/capture-isolation"
	terminationFinalizer          = "webshot.io/termination"
	terminationGraceSeconds int64 = 2
)

// PodConfig holds the settings shared by captures and isolation probes.
type PodConfig struct {
	Image          string
	SeccompProfile string
	ScratchMiB     int64
}

func Name(attemptID uuid.UUID) string {
	return "capture-" + attemptID.String()
}

// Matches checks the scheduling requirements fixed when the Pod was created.
func (c *Client) Matches(p *corev1.Pod, lifetime time.Duration) bool {
	return p.Spec.NodeSelector[IsolationLabel] == c.Config.Generation &&
		p.Spec.ActiveDeadlineSeconds != nil && *p.Spec.ActiveDeadlineSeconds == activeDeadlineSeconds(lifetime)
}

func activeDeadlineSeconds(lifetime time.Duration) int64 {
	return max(int64(lifetime/time.Second), 1)
}

// basePod builds a fresh Pod without credentials, volumes or a verification
// requirement. Both kinds of Pod must exercise the same runtime restrictions.
func (s PodConfig) basePod(name string, lifetime time.Duration) *corev1.Pod {
	// CPU and memory come from the namespace LimitRange.
	scratch := resource.MustParse(fmt.Sprintf("%dMi", s.ScratchMiB))
	term := corev1.NodeSelectorTerm{
		MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64", "arm64"},
		}},
	}
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Labels:     map[string]string{"program": "captured"},
			Finalizers: []string{terminationFinalizer},
		},
		Spec: corev1.PodSpec{
			RuntimeClassName:              new("webshot-capture-ipv4"),
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         new(activeDeadlineSeconds(lifetime)),
			TerminationGracePeriodSeconds: new(terminationGraceSeconds),
			AutomountServiceAccountToken:  new(false),
			EnableServiceLinks:            new(false),
			NodeSelector: map[string]string{
				corev1.LabelOSStable: "linux",
				CaptureNodeLabel:     "true",
			},
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{term},
				},
			}},
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: new(true),
				RunAsUser:    new(int64(1000)),
				RunAsGroup:   new(int64(1000)),
				FSGroup:      new(int64(1000)),
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeLocalhost, LocalhostProfile: &s.SeccompProfile,
				},
			},
			Containers: []corev1.Container{{
				Name:            "captured",
				Image:           s.Image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: new(false),
					ReadOnlyRootFilesystem:   new(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: scratch},
					Limits:   corev1.ResourceList{corev1.ResourceEphemeralStorage: scratch},
				},
			}},
		},
	}
}

func capturePod(s capture.Config, a store.Attempt, lifetime time.Duration) *corev1.Pod {
	cfg := PodConfig{Image: s.Image, SeccompProfile: s.SeccompProfile, ScratchMiB: s.ScratchMiB}
	// The kubelet measures the lifetime from Pod start. webshotd and egressd
	// enforce the attempt deadline recorded in PostgreSQL.
	p := cfg.basePod(Name(a.AttemptID), lifetime)
	p.Labels["webshot-job"] = a.JobID.String()
	p.Spec.NodeSelector[IsolationLabel] = s.Generation
	container := &p.Spec.Containers[0]
	container.Args = []string{
		"--server", s.ProtocolURL,
		"--token-file", "/attempt/token",
		"--browser-ca", "/attempt/egress-ca.crt",
	}
	container.VolumeMounts = []corev1.VolumeMount{
		{Name: "work", MountPath: "/work"},
		{Name: "work", MountPath: "/tmp"},
		{Name: "attempt", MountPath: "/attempt", ReadOnly: true},
	}
	p.Spec.Volumes = []corev1.Volume{
		{Name: "work", VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: container.Resources.Limits.StorageEphemeral(),
			},
		}},
		{Name: "attempt", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: p.Name, DefaultMode: new(int32(0o440))},
		}},
	}
	return p
}

// ProbePod pins a probe through affinity so the scheduler still checks capacity.
func (s PodConfig) ProbePod(name, node string, args []string, lifetime time.Duration) *corev1.Pod {
	p := s.basePod(name, lifetime)
	p.Labels["webshot-probe"] = "true"
	required := p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	required.NodeSelectorTerms[0].MatchFields = []corev1.NodeSelectorRequirement{{
		Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node},
	}}
	p.Spec.Containers[0].Args = slices.Clone(args)
	return p
}

// Terminated requires a terminal Pod phase and a container ID and finish
// time for every reported container.
func Terminated(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
		return false
	}

	if len(p.Status.ContainerStatuses) == 0 {
		return false
	}

	for _, s := range p.Status.ContainerStatuses {
		terminal := s.State.Terminated
		// Kubernetes may synthesize a terminated state when the runtime's outcome
		// is unknown. That does not prove that the old process stopped.
		if terminal == nil || terminal.ContainerID == "" || terminal.FinishedAt.IsZero() ||
			terminal.Reason == "ContainerStatusUnknown" || terminal.Reason == "NodeLost" {
			return false
		}
	}

	return true
}

// CaptureFailure maps Pod status to a public error code without exposing Kubernetes diagnostics.
func CaptureFailure(p *corev1.Pod) error {
	for _, status := range p.Status.ContainerStatuses {
		if terminal := status.State.Terminated; terminal != nil && terminal.Reason == "OOMKilled" {
			return &capture.Failure{Code: "memory_limit"}
		}
	}

	switch p.Status.Reason {
	case "DeadlineExceeded":
		return &capture.Failure{Code: "timeout"}
	case "Evicted":
		return &capture.Failure{Code: "worker_evicted"}
	}

	return &capture.Failure{Code: "worker_exited"}
}

type finalizerPatch struct {
	Metadata struct {
		UID             types.UID `json:"uid"`
		ResourceVersion string    `json:"resourceVersion"`
		Finalizers      []string  `json:"finalizers"`
	} `json:"metadata"`
}

// FinalizerPatch removes only Webshot's finalizer. A merge patch must send
// an explicit empty array when removing the last finalizer.
func FinalizerPatch(p *corev1.Pod) finalizerPatch {
	var patch finalizerPatch
	patch.Metadata.UID = p.UID
	patch.Metadata.ResourceVersion = p.ResourceVersion
	patch.Metadata.Finalizers = slices.DeleteFunc(slices.Clone(p.Finalizers), func(f string) bool {
		return f == terminationFinalizer
	})
	return patch
}
