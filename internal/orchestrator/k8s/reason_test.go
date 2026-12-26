package k8s

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

func waiting(reason, message string) corev1.ContainerStatus {
	return corev1.ContainerStatus{State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message},
	}}
}

func ended(reason string, code int32) corev1.ContainerStatus {
	st := waiting("CrashLoopBackOff", "back-off 10s restarting failed container")
	st.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: reason, ExitCode: code}
	return st
}

// What oz status and a failed deployment say has to be the cause.
func TestAnAppThatCannotStartSaysWhy(t *testing.T) {
	running := corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	tcp := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}}}
	get := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{Path: "/ready", Port: intstr.FromInt32(8080)}}}

	for name, c := range map[string]struct {
		status corev1.ContainerStatus
		probe  *corev1.Probe
		want   []string
	}{
		"missing image": {waiting("ImagePullBackOff", `Back-off pulling image "x:1"`), nil, []string{"could not be pulled", "x:1"}},
		"root":          {waiting("CreateContainerConfigError", "container has runAsNonRoot and image will run as root"), nil, []string{"runs as root", "numeric USER"}},
		"named user": {waiting("CreateContainerConfigError",
			"container has runAsNonRoot and image has non-numeric user (app), cannot verify user is non-root"), nil, []string{"numeric USER"}},
		"missing secret": {waiting("CreateContainerConfigError", `secret "x" not found`), nil, []string{`secret "x" not found`}},
		"crash":          {ended("Error", 3), nil, []string{"exits with code 3", "logs"}},
		"out of memory":  {ended("OOMKilled", 137), nil, []string{"ran out of memory", "128Mi"}},
		"wrong port":     {running, tcp, []string{"port 8080", "127.0.0.1", "set the port to 0"}},
		"health check":   {running, get, []string{"GET /ready", "8080"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			o, client := testOrchestrator(t)
			spec := testSpec()
			if err := o.ApplyApp(ctx, spec); err != nil {
				t.Fatal(err)
			}
			pod := func(name string, age time.Duration, st corev1.ContainerStatus) *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: name, Namespace: spec.Namespace, Labels: orchestrator.SelectorLabels(spec.Name),
						CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name: spec.Name, ReadinessProbe: c.probe,
						Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("128Mi")}},
					}}},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{st}},
				}
			}
			// An older pod with a trouble of its own, and the previous version
			// still serving. Neither is what is wrong with this one.
			for _, p := range []*corev1.Pod{
				pod("a-new", time.Minute, c.status),
				pod("b-old", time.Hour, waiting("ErrImagePull", "an older failure")),
				pod("c-serving", 2*time.Hour, corev1.ContainerStatus{Ready: true}),
			} {
				if _, err := client.CoreV1().Pods(spec.Namespace).Create(ctx, p, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}

			st, err := o.AppStatus(ctx, spec.Ref)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range c.want {
				if !strings.Contains(st.Message, want) {
					t.Errorf("message = %q, want it to mention %q", st.Message, want)
				}
			}
		})
	}
}
