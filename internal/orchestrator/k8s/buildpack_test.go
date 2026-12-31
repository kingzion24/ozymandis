package k8s

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// Exporting to disk instead of to a registry asks four things of the pod that
// exporting to a registry does not, and a build with no Dockerfile failed on
// each in turn. Whether the lifecycle is happy is for the end-to-end run to
// say; this keeps the three steps agreeing with each other.
func TestABuildpackBuildHasWhatExportingToDiskNeeds(t *testing.T) {
	pod := buildJob("build-x", buildReq(), "registry-secret", "").Spec.Template.Spec
	order := names(pod.InitContainers)
	fetch, build := slices.Index(order, runImageContainer), slices.Index(order, buildpackContainer)
	if fetch < 0 || fetch > build || fetch < slices.Index(order, dockerfileContainer) {
		t.Fatalf("steps = %v, want the run image fetched after the Dockerfile step and before the buildpacks", order)
	}

	// It is laid out where the lifecycle looks for the image it is told of.
	repo, tag, _ := strings.Cut(runImage, ":")
	if want := buildpackLayoutDir + "/" + repo + "/" + tag; runImageDir != want {
		t.Errorf("the run image is put in %s, and the lifecycle looks in %s", runImageDir, want)
	}
	fetching, building := pod.InitContainers[fetch], pod.InitContainers[build]
	if !strings.Contains(script(fetching), runImageDir) {
		t.Error("the run image is not put where it is looked for")
	}
	if !strings.Contains(script(fetching), dockerfileMarker) {
		t.Error("the run image is fetched for a build that has a Dockerfile")
	}
	for _, want := range []string{
		"-run-image=" + runImage,
		// The step that pushes is another user, of the same group.
		"chmod -R g+rX " + builtImageDir,
	} {
		if !strings.Contains(script(building), want) {
			t.Errorf("the buildpack step does not say %q", want)
		}
	}
	if !slices.Contains(building.Env, corev1.EnvVar{Name: "CNB_EXPERIMENTAL_MODE", Value: "quiet"}) {
		t.Error("the lifecycle refuses to export to disk unless experimental features are allowed")
	}

	// skopeo ends the path at the first colon, so an image whose registry has
	// a port could not be read back from a directory named after it.
	if strings.Contains(builtImageDir, ":") {
		t.Errorf("%s has a colon in it", builtImageDir)
	}
	if push := pod.Containers[0]; !slices.Contains(push.Env, corev1.EnvVar{Name: "BUILT_DIR", Value: builtImageDir}) {
		t.Error("the push step does not read the image the buildpack step wrote")
	}
	for _, m := range fetching.VolumeMounts {
		if m.Name == "registry" {
			t.Error("the run image is public, and fetching it has the push credential")
		}
	}
}

func script(c corev1.Container) string { return strings.Join(c.Args, "\n") }
