package backup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runScript runs one of the scripts against stand-ins for the programs it calls.
// The database refuses the first two connections, as it refuses a pod the
// network policy has not heard of yet, or never accepts one.
func runScript(t *testing.T, script string, everAccepts bool) (calls, output string, err error) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	accepts := "exit 2"
	if everAccepts {
		accepts = `[ "$(grep -c ready "$LOG")" -gt 2 ]`
	}
	for name, body := range map[string]string{
		"restic":     `[ "$1" != cat ] || exit 0; echo "restic $1" >>"$LOG"; [ "$1" != backup ] || cat >/dev/null`,
		"psql":       `echo psql >>"$LOG"; cat >/dev/null`,
		"pg_dump":    `echo pg_dump >>"$LOG"`,
		"pg_isready": `echo ready >>"$LOG"; ` + accepts,
		// Every sleep passes twenty seconds.
		"sleep": `echo 1 >>"$LOG.slept"`,
		"date":  `echo $(( $(wc -l <"$LOG.slept" 2>/dev/null || echo 0) * 20 ))`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "LOG=" + log, "PGUSER=u", "PGDATABASE=d", "RESTIC_REPOSITORY=r"}
	out, err := cmd.CombinedOutput()
	b, _ := os.ReadFile(log)
	return strings.Join(strings.Fields(string(b)), " "), string(out), err
}

func TestTheDatabaseIsWaitedFor(t *testing.T) {
	target := Target{Kind: KindPostgres, Name: "db", Service: "db", Port: 5432}
	for name, c := range map[string]struct{ script, then string }{
		"backup":  {BackupScript(DefaultPolicy(), target), "pg_dump"},
		"restore": {RestoreScript(target, "abc123"), "psql"},
	} {
		calls, out, err := runScript(t, c.script, true)
		if err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
		if waited, after, _ := strings.Cut(calls, "ready ready ready"); waited != "" || !strings.Contains(after, c.then) {
			t.Errorf("%s: ran %q, want it to wait for the database and then use it", name, calls)
		}

		// And not for ever, nor without saying what was wrong. Nothing may be
		// stored: a dump that never started would be the newest snapshot.
		calls, out, err = runScript(t, c.script, false)
		if err == nil || !strings.Contains(out, "did not accept a connection") {
			t.Errorf("%s: err = %v, output %q, want it to give up and say so", name, err, out)
		}
		if strings.Contains(calls, c.then) || strings.Contains(calls, "restic") {
			t.Errorf("%s: ran %q against a database that never answered", name, calls)
		}
	}
}
