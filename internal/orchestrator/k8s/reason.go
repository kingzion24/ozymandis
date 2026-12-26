package k8s

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

// waitingReason says why an app's new pods are not serving, or nothing when no
// pod has an answer.
//
// A Deployment knows only that it "does not have minimum availability". The
// cause is on the pod, and without it a refused image, a crash and a wrong port
// all read the same.
func (o *Orchestrator) waitingReason(ctx context.Context, ref orchestrator.Ref) string {
	pods, err := o.client.CoreV1().Pods(ref.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(orchestrator.SelectorLabels(ref.Name)).String(),
	})
	if err != nil {
		// The status itself was read. A missing explanation is not a reason to
		// withhold it.
		o.log.Warn("could not read why an app is not ready", "app", ref.String(), "error", err)
		return ""
	}

	// The newest pod that has something to say: the older ones belong to the
	// version being replaced.
	var newest *corev1.Pod
	var reason string
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil || newest != nil && p.CreationTimestamp.Before(&newest.CreationTimestamp) {
			continue
		}
		if r := podReason(p); r != "" {
			newest, reason = p, r
		}
	}
	return reason
}

// podReason explains one pod that is not ready, in terms of what to change.
func podReason(p *corev1.Pod) string {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return "no node can take it: " + c.Message
		}
	}
	for i, st := range p.Status.ContainerStatuses {
		if st.Ready {
			continue
		}
		if w := st.State.Waiting; w != nil {
			switch w.Reason {
			case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull":
				return "the image could not be pulled: " + w.Message
			case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
				// The kubelet's two wordings, for a user it knows is root and for
				// a name it cannot look up.
				if strings.Contains(w.Message, "runAsNonRoot") {
					return "the image runs as root, or names its user instead of numbering it, " +
						"and neither is allowed here — use an image with a numeric USER other than 0"
				}
				return "the container could not be created: " + w.Message
			}
		}

		ended := st.State.Terminated
		if ended == nil {
			ended = st.LastTerminationState.Terminated
		}
		if ended != nil {
			if ended.Reason == "OOMKilled" {
				return "it ran out of memory and was stopped" + memoryLimit(p, i) + " — raise the app's memory limit"
			}
			return fmt.Sprintf("it starts and then exits with code %d — its logs say why", ended.ExitCode)
		}
		if st.State.Running != nil && i < len(p.Spec.Containers) {
			return probeReason(p.Spec.Containers[i].ReadinessProbe)
		}
	}
	return ""
}

func memoryLimit(p *corev1.Pod, i int) string {
	if i >= len(p.Spec.Containers) {
		return ""
	}
	limit := p.Spec.Containers[i].Resources.Limits.Memory()
	if limit.IsZero() {
		return ""
	}
	return " at its limit of " + limit.String()
}

// probeReason is for a container that is running and not ready, which means its
// readiness check has not passed.
func probeReason(probe *corev1.Probe) string {
	switch {
	case probe == nil:
		return ""
	case probe.TCPSocket != nil:
		return fmt.Sprintf("it is running, but nothing is listening on port %s yet — "+
			"check that this is the port it uses and that it listens on 0.0.0.0 and not "+
			"only on 127.0.0.1, or set the port to 0 if it takes no traffic",
			probe.TCPSocket.Port.String())
	case probe.HTTPGet != nil:
		return fmt.Sprintf("it is running, but its health check, GET %s on port %s, is not passing",
			probe.HTTPGet.Path, probe.HTTPGet.Port.String())
	}
	return ""
}
