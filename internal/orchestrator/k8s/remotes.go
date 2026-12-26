package k8s

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

var _ orchestrator.RemoteReader = (*Orchestrator)(nil)

const (
	// remoteTimeout is how long one repository gets to answer, and remoteBatch
	// how many are asked at once. Between them a few dead hosts cost seconds
	// and not the pass.
	remoteTimeout = 15
	remoteBatch   = 8

	// remotesMax caps a pass. Below the five minutes between passes, so that
	// one cannot still be running when the next starts.
	remotesMax = 280 * time.Second

	remotesContainer = "read-heads"
)

// RemoteHeads reads the head of each repository's branch, in one Job.
//
// It runs in the build namespace with what a clone runs with: the same account,
// network fence, user and way of holding a key. Several teams' deploy keys are
// mounted into this one pod, which a build must never do. The difference is
// that a build runs what a repository contains, and nothing here does: git asks
// for a list of refs and no repository's content arrives.
func (o *Orchestrator) RemoteHeads(
	ctx context.Context, reqs []orchestrator.RemoteRequest,
) (map[string]orchestrator.RemoteHead, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if err := o.ensureBuildNamespace(ctx); err != nil {
		return nil, err
	}

	// A name of its own every time. Each replica polls, and under a shared name
	// they would delete each other's Job.
	name := "poll-" + rand.String(8)
	limit := remotesLimit(len(reqs))

	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := o.deleteTaskJob(clean, BuildNamespace, name); err != nil {
			o.log.Warn("could not remove a poll", "job", name, "error", err)
		}
		err := o.client.CoreV1().Secrets(BuildNamespace).Delete(clean, name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			o.log.Warn("could not remove the keys a poll used", "secret", name, "error", err)
		}
	}()

	sec, err := o.client.CoreV1().Secrets(BuildNamespace).
		Create(ctx, remotesSecret(name, reqs), metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: store the keys for a poll: %w", err)
	}
	job, err := o.client.BatchV1().Jobs(BuildNamespace).
		Create(ctx, remotesJob(name, reqs, limit), metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: create poll job: %w", err)
	}

	// Owned by the Job, so that if this process dies before the cleanup above,
	// the keys go when the Job's TTL removes it and do not stay for good.
	sec.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID,
	}}
	if _, err := o.client.CoreV1().Secrets(BuildNamespace).
		Update(ctx, sec, metav1.UpdateOptions{}); err != nil {
		return nil, fmt.Errorf("k8s: tie the keys to a poll: %w", err)
	}

	done, err := o.awaitJob(ctx, BuildNamespace, name, limit+30*time.Second)
	if err != nil {
		return nil, err
	}
	out := o.taskLog(ctx, BuildNamespace, name)
	if !done && out == "" {
		return nil, fmt.Errorf("k8s: the poll %s failed and printed nothing", name)
	}
	return parseRemoteHeads(out, reqs), nil
}

// remotesLimit is what a pass over n repositories may take when every one of
// them is slow: scheduling, the network fence, then batch after batch.
func remotesLimit(n int) time.Duration {
	batches := (n + remoteBatch - 1) / remoteBatch
	limit := time.Duration(60+fenceWait+batches*(remoteTimeout+1)) * time.Second
	return min(limit, remotesMax)
}

func remoteKeyName(i int) string { return "key-" + strconv.Itoa(i) }

func remotesSecret(name string, reqs []orchestrator.RemoteRequest) *corev1.Secret {
	data := map[string][]byte{"passwd": buildPasswdLine()}
	for i, r := range reqs {
		if len(r.SSHKey) > 0 {
			data[remoteKeyName(i)] = r.SSHKey
		}
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: BuildNamespace,
			Labels: map[string]string{orchestrator.LabelManagedBy: orchestrator.ManagedByValue},
		},
		Data: data,
	}
}

// remotesScript prints one line per repository: its index, "ok" or "err", and
// the commit or the reason, separated by tabs.
//
// The addresses arrive as environment variables and are read by name, never
// spliced into the text, for the reason cloneStep gives.
//
// The reason is the first line git or ssh wrote that is not a warning. The last
// is "and the repository exists.", the end of the advice git prints for every
// failure over ssh, which says nothing about this one.
var remotesScript = `
export GIT_TERMINAL_PROMPT=0
one() {
  url=$(printenv "REPO_$1"); ref=$(printenv "REF_$1")
  if [ -f "/ssh/key-$1" ]; then
    export GIT_SSH_COMMAND="` + gitSSHCommand(`/ssh/key-$1`) + `"
  fi
  timeout ` + strconv.Itoa(remoteTimeout) + ` git ls-remote -- "$url" "refs/heads/$ref" >"/tmp/out.$1" 2>"/tmp/err.$1"
  code=$?
  sha=$(head -n1 "/tmp/out.$1" | cut -f1)
  if [ "$code" -eq 0 ] && [ -n "$sha" ]; then
    printf '%s\tok\t%s\n' "$1" "$sha" >"/tmp/line.$1"
    return
  fi
  if [ "$code" -eq 0 ]; then
    why="it has no branch named $ref"
  elif [ "$code" -eq 124 ] || [ "$code" -eq 143 ]; then
    why="no answer within ` + strconv.Itoa(remoteTimeout) + ` seconds"
  else
    why=$(grep -v '^Warning: ' "/tmp/err.$1" | grep . | head -n1 | tr '\t' ' ' | sed -E 's#([a-z+]+://)[^/@ ]*@#\1#g')
  fi
  printf '%s\terr\t%s\n' "$1" "${why:-git exited $code}" >"/tmp/line.$1"
}
i=0
while [ "$i" -lt "$COUNT" ]; do
  n=0; batch=""
  while [ "$n" -lt ` + strconv.Itoa(remoteBatch) + ` ] && [ "$i" -lt "$COUNT" ]; do
    one "$i" & batch="$batch $i"
    i=$((i+1)); n=$((n+1))
  done
  wait
  for j in $batch; do cat "/tmp/line.$j"; done
done
`

func remotesJob(name string, reqs []orchestrator.RemoteRequest, limit time.Duration) *batchv1.Job {
	var backoff int32
	deadline := int64(limit.Seconds())
	ttl := int32(600)

	labels := map[string]string{
		orchestrator.LabelManagedBy: orchestrator.ManagedByValue,
		taskLabel:                   name,
	}

	env := []corev1.EnvVar{{Name: "COUNT", Value: strconv.Itoa(len(reqs))}}
	keys := []corev1.KeyToPath{}
	for i, r := range reqs {
		n := strconv.Itoa(i)
		env = append(env,
			corev1.EnvVar{Name: "REPO_" + n, Value: r.RepoURL},
			corev1.EnvVar{Name: "REF_" + n, Value: r.Ref})
		if len(r.SSHKey) > 0 {
			keys = append(keys, corev1.KeyToPath{Key: remoteKeyName(i), Path: remoteKeyName(i)})
		}
	}

	// The modes sshVolumes uses, for the reasons it gives.
	private, readable := int32(0o400), int32(0o444)
	volumes := []corev1.Volume{{
		Name: passwdVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: name, DefaultMode: &readable,
			Items: []corev1.KeyToPath{{Key: "passwd", Path: "passwd"}},
		}},
	}}
	mounts := []corev1.VolumeMount{{
		Name: passwdVolume, MountPath: passwdPath, SubPath: "passwd", ReadOnly: true,
	}}
	if len(keys) > 0 {
		volumes = append(volumes, corev1.Volume{
			Name: sshVolume,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: name, DefaultMode: &private, Items: keys,
			}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: sshVolume, MountPath: "/ssh", ReadOnly: true})
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: BuildNamespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           BuildServiceAccount,
					AutomountServiceAccountToken: boolPtr(false),
					SecurityContext:              &corev1.PodSecurityContext{FSGroup: int64Ptr(cnbGID)},
					Volumes:                      volumes,
					InitContainers:               []corev1.Container{bounded(fenceStep())},
					Containers: []corev1.Container{bounded(corev1.Container{
						Name:            remotesContainer,
						Image:           gitImage,
						Command:         []string{"/bin/sh", "-uc"},
						Args:            []string{remotesScript},
						Env:             env,
						SecurityContext: hardened(buildUID),
						VolumeMounts:    mounts,
					})},
				},
			},
		},
	}
}

// urlCredentials is the user:password@ part of an address, wherever in a line it
// is. The script removes it too; this is the copy that reaches a log.
var urlCredentials = regexp.MustCompile(`([a-z+]+://)[^/@\s]*@`)

// parseRemoteHeads reads the script's lines back to the keys that were asked for.
//
// A line that makes no sense is skipped, and its repository is then missing from
// the answer, which the caller reports. A commit is checked to be one: it is
// about to be written down as what the branch points at.
func parseRemoteHeads(out string, reqs []orchestrator.RemoteRequest) map[string]orchestrator.RemoteHead {
	heads := map[string]orchestrator.RemoteHead{}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		i, err := strconv.Atoi(parts[0])
		if err != nil || i < 0 || i >= len(reqs) {
			continue
		}
		value := strings.TrimSpace(parts[2])
		switch {
		case parts[1] == "ok" && commitRE.MatchString(value):
			heads[reqs[i].Key] = orchestrator.RemoteHead{SHA: value}
		case parts[1] == "err":
			heads[reqs[i].Key] = orchestrator.RemoteHead{
				Err: urlCredentials.ReplaceAllString(value, "$1"),
			}
		}
	}
	return heads
}

// commitRE is a full commit id, SHA-1 or SHA-256.
var commitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
