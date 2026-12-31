package k8s

import (
	"context"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"reflect"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

// The cluster views were written for a single-owner engine, where everything in
// the cluster belonged to the person looking. Teams made that false: a member of
// one team must not be shown another team's workload names, namespaces or
// volumes, and a cluster page is the easiest place to forget that.

func seedForeign(t *testing.T, o *Orchestrator) {
	t.Helper()
	ctx := context.Background()

	mine := orchestrator.AppSpec{
		Ref:      orchestrator.Ref{Owner: "team-a", Namespace: "ozymandis-a", Name: "mine"},
		Image:    "nginx:alpine",
		Replicas: 1,
		Port:     8080,
	}
	theirs := orchestrator.AppSpec{
		Ref:      orchestrator.Ref{Owner: "team-b", Namespace: "ozymandis-b", Name: "theirs"},
		Image:    "nginx:alpine",
		Replicas: 1,
		Port:     8080,
	}
	for _, spec := range []orchestrator.AppSpec{mine, theirs} {
		if err := o.EnsureNamespace(ctx, orchestrator.NamespaceSpec{
			Owner: spec.Ref.Owner, Name: spec.Ref.Namespace,
		}); err != nil {
			t.Fatalf("EnsureNamespace %s: %v", spec.Ref.Namespace, err)
		}
		if err := o.ApplyApp(ctx, spec); err != nil {
			t.Fatalf("ApplyApp %s: %v", spec.Ref.Name, err)
		}
	}
}

func TestPodsAreScopedToTheirOwner(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	seedForeign(t, o)

	// Pods are created by the Deployment in a real cluster; the fake makes none,
	// so stand them up with the labels the pod template carries.
	for _, p := range []struct{ ns, name, owner, app string }{
		{"ozymandis-a", "mine-abc", "team-a", "mine"},
		{"ozymandis-b", "theirs-xyz", "team-b", "theirs"},
	} {
		if _, err := client.CoreV1().Pods(p.ns).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: p.name, Namespace: p.ns,
				Labels: map[string]string{
					orchestrator.LabelManagedBy: orchestrator.ManagedByValue,
					orchestrator.LabelApp:       p.app,
					orchestrator.LabelOwner:     p.owner,
				},
			},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create pod %s: %v", p.name, err)
		}
	}

	pods, err := o.Pods(ctx, orchestrator.PodListOptions{Owner: "team-a"})
	if err != nil {
		t.Fatalf("Pods: %v", err)
	}
	for _, p := range pods {
		if p.Namespace == "ozymandis-b" || p.Name == "theirs-xyz" {
			t.Fatalf("team-a was shown team-b's pod %s/%s", p.Namespace, p.Name)
		}
	}
	if len(pods) != 1 {
		t.Fatalf("pods = %d, want only team-a's one", len(pods))
	}
}

func TestVolumesAreScopedToTheirOwner(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	for _, v := range []struct{ ns, name, owner string }{
		{"ozymandis-a", "data-a", "team-a"},
		{"ozymandis-b", "data-b", "team-b"},
	} {
		if _, err := client.CoreV1().PersistentVolumeClaims(v.ns).Create(ctx,
			&corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: v.name, Namespace: v.ns,
					Labels: map[string]string{
						orchestrator.LabelManagedBy: orchestrator.ManagedByValue,
						orchestrator.LabelOwner:     v.owner,
					},
				},
			}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create pvc %s: %v", v.name, err)
		}
	}

	vols, err := o.Volumes(ctx, "team-a")
	if err != nil {
		t.Fatalf("Volumes: %v", err)
	}
	for _, v := range vols {
		if v.Name == "data-b" {
			t.Fatal("team-a was shown team-b's volume")
		}
	}
	if len(vols) != 1 {
		t.Fatalf("volumes = %d, want only team-a's one", len(vols))
	}
}

// A volume the engine did not create carries no owner label. It belongs to
// whoever runs the cluster, not to any team, and must not appear for either.
func TestUnmanagedVolumesAreShownToNobody(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if _, err := client.CoreV1().PersistentVolumeClaims("default").Create(ctx,
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "someone-elses", Namespace: "default"},
		}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pvc: %v", err)
	}

	vols, err := o.Volumes(ctx, "team-a")
	if err != nil {
		t.Fatalf("Volumes: %v", err)
	}
	if len(vols) != 0 {
		t.Fatalf("volumes = %v, want none — an unmanaged claim is not a team's", vols)
	}
}

func specWithVolume() orchestrator.AppSpec {
	s := testSpec()
	s.Replicas = 1
	s.Volumes = []orchestrator.VolumeSpec{
		{Name: "data", MountPath: "/var/lib/data", SizeBytes: 2 << 30},
	}
	return s
}

func TestApplyAppCreatesAndMountsTheVolume(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	spec := specWithVolume()

	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}

	pvc, err := client.CoreV1().PersistentVolumeClaims(spec.Namespace).
		Get(ctx, spec.Name+"-data", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pvc: %v", err)
	}
	if got := pvc.Labels[orchestrator.LabelOwner]; got != string(spec.Ref.Owner) {
		t.Errorf("pvc owner label = %q, want %q — the team scoping reads this",
			got, spec.Ref.Owner)
	}

	dep, err := client.AppsV1().Deployments(spec.Namespace).
		Get(ctx, spec.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}

	var mounted bool
	for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/var/lib/data" {
			mounted = true
		}
	}
	if !mounted {
		t.Fatal("the container has no mount for the volume that was created")
	}
}

// A rolling update starts the new pod before the old one stops. With a
// ReadWriteOnce claim the new pod cannot mount what the old one holds, so it
// waits forever and the deploy never finishes.
func TestVolumesForceRecreateStrategy(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if err := o.ApplyApp(ctx, specWithVolume()); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	dep, err := client.AppsV1().Deployments("ozymandis-demo").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("strategy = %q, want Recreate — a rolling update deadlocks on a "+
			"ReadWriteOnce claim", dep.Spec.Strategy.Type)
	}
}

// And without storage it must stay rolling: recreating every deploy would be
// downtime nobody asked for.
func TestNoVolumesLeavesTheStrategyRolling(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if err := o.ApplyApp(ctx, testSpec()); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	dep, err := client.AppsV1().Deployments("ozymandis-demo").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		t.Fatal("a workload with no storage was made to recreate on every deploy")
	}
}

// Detaching the last volume must return the workload to rolling updates.
func TestRemovingTheLastVolumeRestoresRollingUpdates(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if err := o.ApplyApp(ctx, specWithVolume()); err != nil {
		t.Fatalf("ApplyApp with volume: %v", err)
	}
	if err := o.ApplyApp(ctx, testSpec()); err != nil {
		t.Fatalf("ApplyApp without: %v", err)
	}

	dep, err := client.AppsV1().Deployments("ozymandis-demo").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		t.Fatal("the workload still recreates after its last volume was detached")
	}
}

// The claim outlives the apply that stopped mentioning it. Deleting storage is
// a separate act with its own confirmation, never a side effect of an edit.
func TestDetachingAVolumeDoesNotDeleteTheClaim(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if err := o.ApplyApp(ctx, specWithVolume()); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	if err := o.ApplyApp(ctx, testSpec()); err != nil {
		t.Fatalf("ApplyApp without: %v", err)
	}

	if _, err := client.CoreV1().PersistentVolumeClaims("ozymandis-demo").
		Get(ctx, "web-data", metav1.GetOptions{}); err != nil {
		t.Fatalf("the claim was destroyed by an edit that merely detached it: %v", err)
	}
}

// The live sequence: an app is created, and storage is attached afterwards.
// Applying a volume to a Deployment that already exists is the ordinary case,
// and it is not the same code path as creating one with a volume already on it.
func TestAttachingAVolumeToAnExistingWorkload(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if err := o.ApplyApp(ctx, testSpec()); err != nil {
		t.Fatalf("ApplyApp without volume: %v", err)
	}
	if err := o.ApplyApp(ctx, specWithVolume()); err != nil {
		t.Fatalf("ApplyApp with volume: %v", err)
	}

	dep, err := client.AppsV1().Deployments("ozymandis-demo").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}

	var mounted bool
	for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/var/lib/data" {
			mounted = true
		}
	}
	if !mounted {
		t.Errorf("mounts = %+v, want one at /var/lib/data", dep.Spec.Template.Spec.Containers[0].VolumeMounts)
	}
	if dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("strategy = %q, want Recreate", dep.Spec.Strategy.Type)
	}
}

func specWithHealth() orchestrator.AppSpec {
	s := testSpec()
	s.HealthPath = "/healthz"
	return s
}

func TestHealthPathBecomesAReadinessProbe(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if err := o.ApplyApp(ctx, specWithHealth()); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	c := containerOf(t, client, "ozymandis-demo", "web")

	if c.ReadinessProbe == nil {
		t.Fatal("no readiness probe")
	}
	if got := c.ReadinessProbe.HTTPGet.Path; got != "/healthz" {
		t.Fatalf("readiness path = %q", got)
	}
	// Liveness was not asked for, and it restarts containers.
	if c.LivenessProbe != nil {
		t.Fatal("a liveness probe was added without being asked for")
	}
}

func TestLivenessIsOptIn(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	spec := specWithHealth()
	spec.Liveness = true
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	c := containerOf(t, client, "ozymandis-demo", "web")

	if c.LivenessProbe == nil {
		t.Fatal("liveness was asked for and not applied")
	}
	// Liveness must be slower to give up than readiness. Otherwise a container
	// is killed at the same moment it would merely have been taken out of
	// rotation, and a slow start becomes a restart loop.
	if c.LivenessProbe.FailureThreshold <= c.ReadinessProbe.FailureThreshold {
		t.Errorf("liveness gives up at %d failures, readiness at %d — liveness must be more patient",
			c.LivenessProbe.FailureThreshold, c.ReadinessProbe.FailureThreshold)
	}
}

// With no health path an app is ready once something listens on its port. It
// used to be ready as soon as it started, so every deploy sent visitors to a
// process that was not listening yet. Still no liveness probe: that one kills.
func TestNoHealthPathMeansThePortIsTried(t *testing.T) {
	for name, port := range map[string]int32{"a web app": 8080, "postgres": 5432, "redis": 6379} {
		t.Run(name, func(t *testing.T) {
			o, client := testOrchestrator(t)
			spec := testSpec()
			spec.Port = port
			if err := o.ApplyApp(context.Background(), spec); err != nil {
				t.Fatalf("ApplyApp: %v", err)
			}
			first := containerOf(t, client, "ozymandis-demo", "web")
			p := first.ReadinessProbe
			if p == nil || p.TCPSocket == nil || p.TCPSocket.Port.IntVal != port {
				t.Fatalf("readiness probe = %+v, want a connection to port %d", p, port)
			}
			if p.HTTPGet != nil {
				t.Error("it asks for a page, which not every app has")
			}
			if first.LivenessProbe != nil {
				t.Error("a liveness probe nobody asked for would restart the app")
			}

			if err := o.ApplyApp(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
			if again := containerOf(t, client, "ozymandis-demo", "web"); !reflect.DeepEqual(first, again) {
				t.Error("the same spec applied twice gave a different container, which restarts it")
			}
		})
	}
}

// A worker listens on nothing, and says so with a port of 0.
func TestNoPortMeansNoProbe(t *testing.T) {
	o, client := testOrchestrator(t)
	spec := testSpec()
	spec.Port = 0
	if err := o.ApplyApp(context.Background(), spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	if c := containerOf(t, client, "ozymandis-demo", "web"); c.ReadinessProbe != nil || c.LivenessProbe != nil {
		t.Fatal("a worker was given a probe it can never pass")
	}
}

func containerOf(
	t *testing.T, client *fake.Clientset, ns, name string,
) corev1.Container {
	t.Helper()
	dep, err := client.AppsV1().Deployments(ns).Get(
		context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	return dep.Spec.Template.Spec.Containers[0]
}

// An internal workload speaks its own protocol, so its Service has to expose
// the port it actually listens on.
//
// The fixed service port exists so that ingress configuration does not change
// when an app changes its port. Nothing routes to an internal app through
// ingress, and a connection string naming 5432 that reaches a Service
// listening on 80 is a database nobody can connect to.
func TestInternalServiceExposesTheRealPort(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	spec := testSpec()
	spec.Port = 5432
	spec.Internal = true
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}

	svc, err := client.CoreV1().Services(spec.Namespace).
		Get(ctx, spec.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get service: %v", err)
	}
	if got := svc.Spec.Ports[0].Port; got != 5432 {
		t.Fatalf("service port = %d, want the workload's own 5432", got)
	}
}

// And a public one keeps the fixed port, so ingress stays stable.
func TestPublicServiceKeepsTheFixedPort(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)

	if err := o.ApplyApp(ctx, testSpec()); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	svc, err := client.CoreV1().Services("ozymandis-demo").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get service: %v", err)
	}
	if got := svc.Spec.Ports[0].Port; got != servicePort {
		t.Fatalf("service port = %d, want the fixed %d", got, servicePort)
	}
}

// A container that was killed and restarted is Running, and nothing in its
// current state says it ever stopped. The last termination is the only record
// of why — and for an out-of-memory kill, the only thing that turns a restart
// count into something a person can act on.
func TestPodsCarryHowTheContainerLastStopped(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	killedAt := metav1.NewTime(time.Now().Add(-10 * time.Minute).Truncate(time.Second))

	if _, err := client.CoreV1().Pods("ozymandis-a").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-abc", Namespace: "ozymandis-a",
			Labels: map[string]string{
				orchestrator.LabelManagedBy: orchestrator.ManagedByValue,
				orchestrator.LabelApp:       "web",
				orchestrator.LabelOwner:     "team-a",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "web", Ready: true, RestartCount: 3,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						Reason: "OOMKilled", ExitCode: 137, FinishedAt: killedAt,
					},
				},
			}},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod: %v", err)
	}

	pods, err := o.Pods(ctx, orchestrator.PodListOptions{Owner: "team-a"})
	if err != nil {
		t.Fatalf("Pods: %v", err)
	}
	if len(pods) != 1 {
		t.Fatalf("got %d pods, want 1", len(pods))
	}
	p := pods[0]
	if p.Reason != "" {
		t.Errorf("Reason = %q for a pod that is running now", p.Reason)
	}
	if p.LastExitReason != "OOMKilled" || p.LastExitCode != 137 {
		t.Errorf("last exit = %q (%d), want OOMKilled (137)", p.LastExitReason, p.LastExitCode)
	}
	if !p.LastExitAt.Equal(killedAt.Time) {
		t.Errorf("LastExitAt = %v, want %v", p.LastExitAt, killedAt.Time)
	}
}

// Applying a spec never destroys storage, and dropping a volume from one
// leaves its claim alone. RemoveVolume is the delete — the only one — and it
// removes exactly the claim it is asked for.
func TestRemoveVolumeDeletesOnlyTheNamedClaim(t *testing.T) {
	ctx := context.Background()
	o, client := testOrchestrator(t)
	spec := specWithVolume()
	spec.Volumes = append(spec.Volumes,
		orchestrator.VolumeSpec{Name: "cache", MountPath: "/var/cache/app", SizeBytes: 1 << 30})
	if err := o.ApplyApp(ctx, spec); err != nil {
		t.Fatalf("ApplyApp: %v", err)
	}
	claims := client.CoreV1().PersistentVolumeClaims(spec.Namespace)

	// Detached by an apply: both claims are still there.
	detached := spec
	detached.Volumes = spec.Volumes[1:]
	if err := o.ApplyApp(ctx, detached); err != nil {
		t.Fatalf("ApplyApp without the volume: %v", err)
	}
	if _, err := claims.Get(ctx, spec.Name+"-data", metav1.GetOptions{}); err != nil {
		t.Fatalf("an apply removed a claim the spec merely stopped mentioning: %v", err)
	}

	if err := o.RemoveVolume(ctx, spec.Ref, "data"); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
	if _, err := claims.Get(ctx, spec.Name+"-data", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the claim is still there after RemoveVolume: err = %v", err)
	}
	if _, err := claims.Get(ctx, spec.Name+"-cache", metav1.GetOptions{}); err != nil {
		t.Errorf("RemoveVolume took a claim it was not asked for: %v", err)
	}

	// Removing what is already gone is the retry of a delete that half
	// finished, and must not be an error.
	if err := o.RemoveVolume(ctx, spec.Ref, "data"); err != nil {
		t.Errorf("RemoveVolume twice: %v", err)
	}
}
