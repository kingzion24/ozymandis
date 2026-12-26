package k8s

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

func remoteReqs() []orchestrator.RemoteRequest {
	return []orchestrator.RemoteRequest{
		{Key: "app-a", RepoURL: "https://git.test/a.git", Ref: "main"},
		{Key: "app-b", RepoURL: "ssh://git@git.test/b.git", Ref: "main", SSHKey: []byte("PRIVATE KEY B")},
	}
}

// Kubernetes refuses to start a root image under runAsNonRoot unless a user is
// named, and the git image is one. The poll this replaced named none, so its
// pod never started and every pass timed out.
func TestThePollPodCanStart(t *testing.T) {
	pod := remotesJob("poll-x", remoteReqs(), remotesMax).Spec.Template.Spec
	if len(pod.InitContainers) != 1 || pod.InitContainers[0].Name != fenceContainer {
		t.Error("the poll does not wait for its network policy first")
	}
	for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
		sc := c.SecurityContext
		if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser == 0 {
			t.Errorf("%s names no non-root user, so it cannot start", c.Name)
		}
		if c.Resources.Limits.Memory().IsZero() {
			t.Errorf("%s has no memory limit", c.Name)
		}
	}
}

func TestAPollKeepsKeysOutOfTheEnvironment(t *testing.T) {
	reqs := remoteReqs()
	job := remotesJob("poll-x", reqs, remotesMax)
	pod := job.Spec.Template.Spec
	for _, e := range pod.Containers[0].Env {
		if strings.Contains(e.Value, "PRIVATE") {
			t.Errorf("the key is in the environment variable %s", e.Name)
		}
	}
	if strings.Contains(pod.Containers[0].Args[0], "git.test") {
		t.Error("an address is written into the script, where it can be a command")
	}

	var found bool
	for _, v := range pod.Volumes {
		if v.Name != sshVolume {
			continue
		}
		found = true
		if v.Secret.DefaultMode == nil || *v.Secret.DefaultMode != 0o400 {
			t.Errorf("the key's mode is %v, want 0400", v.Secret.DefaultMode)
		}
		// Only the entry that has a key: naming one that is not in the Secret
		// stops the pod from starting at all.
		if len(v.Secret.Items) != 1 || v.Secret.Items[0].Key != "key-1" {
			t.Errorf("mounted keys = %v, want key-1 alone", v.Secret.Items)
		}
	}
	if !found {
		t.Error("the deploy key is not mounted")
	}
}

// However a pass ends, the keys it used and its Job go with it.
func TestAPollLeavesNothingBehind(t *testing.T) {
	for name, cond := range map[string]batchv1.JobConditionType{
		"success": batchv1.JobComplete, "failure": batchv1.JobFailed,
	} {
		t.Run(name, func(t *testing.T) {
			o, client := testOrchestrator(t)
			f := client
			var jobs, keys int
			f.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
				jobs++
				j := a.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
				j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue}}
				return false, nil, nil
			})
			f.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
				s := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
				keys = len(s.Data) - 1 // besides passwd
				if jobs != 0 {
					t.Error("the Job came before its keys, so its pod fails to mount them at first")
				}
				return false, nil, nil
			})
			var owned bool
			f.PrependReactor("update", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
				owned = len(a.(k8stesting.UpdateAction).GetObject().(*corev1.Secret).OwnerReferences) == 1
				return false, nil, nil
			})
			_, _ = o.RemoteHeads(context.Background(), remoteReqs())

			if jobs != 1 || keys != 1 {
				t.Errorf("made %d jobs holding %d keys, want one of each", jobs, keys)
			}
			if !owned {
				t.Error("the keys are not owned by the Job, so a crash would leave them for good")
			}
			ctx := context.Background()
			if l, _ := client.BatchV1().Jobs(BuildNamespace).List(ctx, metav1.ListOptions{}); len(l.Items) != 0 {
				t.Error("the Job was left behind")
			}
			if l, _ := client.CoreV1().Secrets(BuildNamespace).List(ctx, metav1.ListOptions{}); len(l.Items) != 0 {
				t.Error("the keys were left behind")
			}
		})
	}
}

func TestParseRemoteHeads(t *testing.T) {
	sha := strings.Repeat("a1", 20)
	reqs := []orchestrator.RemoteRequest{{Key: "a"}, {Key: "b"}, {Key: "c"}, {Key: "d"}}
	got := parseRemoteHeads("0\tok\t"+sha+"\n"+
		"1\terr\tfatal: unable to access 'https://user:t0ken@git.test/x/': 403\n"+
		"2\tok\tnot a commit\n"+
		"9\tok\t"+sha+"\n"+
		"noise\n", reqs)

	if got["a"].SHA != sha || got["a"].Err != "" {
		t.Errorf("a = %+v", got["a"])
	}
	// One that cannot be read leaves the others alone, and says why without the
	// credential that was in its address.
	if e := got["b"].Err; e == "" || strings.Contains(e, "t0ken") || !strings.Contains(e, "https://git.test") {
		t.Errorf("b = %q", e)
	}
	if len(got) != 2 {
		t.Errorf("got %d entries from two good lines: %v", len(got), got)
	}
}

// The script itself, with a stand-in for git: what it prints is what the parser
// reads, and the pod's log must not hold a token either.
func TestThePollScript(t *testing.T) {
	for _, c := range []string{"sh", "timeout", "printenv"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("no %s here", c)
		}
	}
	dir := t.TempDir()
	sha := strings.Repeat("b2", 20)
	git := `#!/bin/sh
case "$3" in
  *good*)  printf '` + sha + `\trefs/heads/main\n' ;;
  *empty*) ;;
  *ssh*)   printf 'Warning: Permanently added x\ngit@h: Permission denied (publickey).\nfatal: Could not read\n\nand the repository exists.\n' >&2; exit 128 ;;
  *)       echo "fatal: unable to access '$3'" >&2; exit 128 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(git), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-uc", strings.ReplaceAll(remotesScript, "/tmp/", dir+"/"))
	cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "COUNT=10",
		"REPO_0=https://h/good", "REPO_1=https://h/empty", "REPO_2=https://user:t0ken@h/bad",
		"REPO_3=ssh://git@h/x", "REF_1=gone"}
	for i := range 10 {
		n := string(rune('0' + i))
		if i > 3 {
			cmd.Env = append(cmd.Env, "REPO_"+n+"=https://h/good")
		}
		if i != 1 {
			cmd.Env = append(cmd.Env, "REF_"+n+"=main")
		}
	}
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("%v: %s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	if strings.Contains(string(out), "t0ken") {
		t.Errorf("a token reached the pod's log:\n%s", out)
	}
	reqs := make([]orchestrator.RemoteRequest, 10)
	for i := range reqs {
		reqs[i].Key = string(rune('0' + i))
	}
	got := parseRemoteHeads(string(out), reqs)
	// More than one batch, so the second is known to run.
	if len(got) != 10 || got["0"].SHA != sha || got["9"].SHA != sha {
		t.Errorf("heads = %v", got)
	}
	if !strings.Contains(got["1"].Err, "no branch named gone") {
		t.Errorf("a missing branch says %q", got["1"].Err)
	}
	if !strings.Contains(got["3"].Err, "Permission denied") {
		t.Errorf("a refused key says %q, which is not the reason", got["3"].Err)
	}
}
