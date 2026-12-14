package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alex-savin/steward/internal/config"
)

// fakeSystemd is a `systemctl` on PATH that keeps each service's ActiveState
// and InvocationID in files, so a test can see which services a deploy
// restarted and set up what systemd would report.
//
//	restart S     S becomes active with a new invocation, and so does every
//	              service listed in requiredby-S, as systemd restarts the units
//	              that have Requires= on S (one with a fails-X file fails)
//	show ... S    prints S's ActiveState and InvocationID
//	list-jobs     prints the lines in jobs, one per call, then nothing; with a
//	              jobs-forever file, always a job
type fakeSystemd struct {
	state string // the services' files
	log   string // every call's arguments, one line each
}

const fakeSystemctl = `#!/bin/sh
STATE=%STATE%
echo "$@" >> "$STATE/calls.log"
last=""
for a in "$@"; do last="$a"; done
case " $* " in
*" restart "*)
	n=$(cat "$STATE/counter" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$STATE/counter"
	echo active > "$STATE/active-$last"; echo "inv$n" > "$STATE/inv-$last"
	for dep in $(cat "$STATE/requiredby-$last" 2>/dev/null); do
		n=$((n+1)); echo $n > "$STATE/counter"; echo "inv$n" > "$STATE/inv-$dep"
		if [ -e "$STATE/fails-$dep" ]; then echo failed; else echo active; fi > "$STATE/active-$dep"
	done ;;
*" show "*)
	echo "ActiveState=$(cat "$STATE/active-$last" 2>/dev/null || echo inactive)"
	echo "InvocationID=$(cat "$STATE/inv-$last" 2>/dev/null)" ;;
*" list-jobs "*)
	if [ -e "$STATE/jobs-forever" ]; then echo "12 app.service start running"
	elif [ -s "$STATE/jobs" ]; then head -n 1 "$STATE/jobs"; sed -i.bak 1d "$STATE/jobs"; fi ;;
esac
exit 0
`

func newFakeSystemd(t *testing.T) *fakeSystemd {
	t.Helper()
	bin, state := t.TempDir(), t.TempDir()
	script := strings.ReplaceAll(fakeSystemctl, "%STATE%", state)
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &fakeSystemd{state: state, log: filepath.Join(state, "calls.log")}
}

func (f *fakeSystemd) set(t *testing.T, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.state, name), []byte(value+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// restarted lists the services restarted since the last call, in order.
func (f *fakeSystemd) restarted(t *testing.T) []string {
	t.Helper()
	b, _ := os.ReadFile(f.log)
	_ = os.Remove(f.log)
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if svc, ok := strings.CutPrefix(line, "--user restart "); ok {
			out = append(out, svc)
		}
	}
	return out
}

func (f *fakeSystemd) calls(t *testing.T, verb string) int {
	t.Helper()
	b, _ := os.ReadFile(f.log)
	return strings.Count(string(b), "--user "+verb)
}

// quadletProject is a checkout with a database the app requires, and a
// network both use.
type quadletProject struct {
	dir string
	m   *config.Manifest
}

func newQuadletProject(t *testing.T) *quadletProject {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	p := &quadletProject{dir: t.TempDir(), m: &config.Manifest{
		Project:      "demo",
		Stack:        config.StackQuadlet,
		Quadlet:      config.QuadletOptions{Dir: "quadlets"},
		Dependencies: []config.Dependency{{Name: "db", Type: "postgres", StartFirst: true}},
	}}
	p.write(t, "quadlets/db.container", "[Container]\nImage=docker.io/library/postgres:18\nNetwork=demo.network\n")
	p.write(t, "quadlets/app.container", "[Unit]\nRequires=db.service\nAfter=db.service\n[Container]\nImage=localhost/demo:live\nNetwork=demo.network\n")
	p.write(t, "quadlets/demo.network", "[Network]\n")
	return p
}

func (p *quadletProject) write(t *testing.T, rel, data string) {
	t.Helper()
	path := filepath.Join(p.dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (p *quadletProject) deploy(t *testing.T) {
	t.Helper()
	s, err := newQuadletStack(p.m, p.dir, nil, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Deploy(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func equal(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

func TestQuadletDependencyUnchangedLeftRunning(t *testing.T) {
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)

	p.deploy(t)
	equal(t, "first deploy", sd.restarted(t), "db.service", "app.service")

	p.deploy(t)
	equal(t, "nothing changed", sd.restarted(t), "app.service")

	p.write(t, "quadlets/db.container", "[Container]\nImage=docker.io/library/postgres:19\nNetwork=demo.network\n")
	p.deploy(t)
	equal(t, "database changed", sd.restarted(t), "db.service", "app.service")

	p.deploy(t)
	equal(t, "nothing changed again", sd.restarted(t), "app.service")
}

func TestQuadletDependencyRestartsWhenSharedUnitChanges(t *testing.T) {
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)
	p.deploy(t)
	sd.restarted(t)

	p.write(t, "quadlets/app.container", "[Unit]\nRequires=db.service\n[Container]\nImage=localhost/demo:live\n")
	p.deploy(t)
	equal(t, "the app's own unit changed", sd.restarted(t), "app.service")

	p.write(t, "quadlets/demo.network", "[Network]\nSubnet=10.89.7.0/24\n")
	p.deploy(t)
	equal(t, "the network changed", sd.restarted(t), "db.service", "app.service")
}

func TestQuadletDependencyRestartsWhenNotRunning(t *testing.T) {
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)
	p.deploy(t)
	sd.restarted(t)

	sd.set(t, "active-db.service", "failed")
	p.deploy(t)
	equal(t, "database failed", sd.restarted(t), "db.service", "app.service")
}

func TestQuadletDependencyRestartsWhenSecretChanges(t *testing.T) {
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)
	p.m.Secrets = config.Secrets{Provider: "sops", Files: []config.SecretFile{{Source: "db.env.enc", Destination: "secrets/db.env"}}}
	p.write(t, "secrets/db.env", "POSTGRES_PASSWORD=one\n")
	p.deploy(t)
	sd.restarted(t)

	p.deploy(t)
	equal(t, "secret unchanged", sd.restarted(t), "app.service")

	p.write(t, "secrets/db.env", "POSTGRES_PASSWORD=two\n")
	p.deploy(t)
	equal(t, "secret changed", sd.restarted(t), "db.service", "app.service")
}

// The app has Requires=db.service: restarting the database restarts the app,
// and the deploy doesn't restart it a second time.
func TestQuadletRestartedWithDependencyNotAgain(t *testing.T) {
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)
	sd.set(t, "requiredby-db.service", "app.service")
	sd.set(t, "active-app.service", "active")
	sd.set(t, "inv-app.service", "running-before")

	p.deploy(t)
	equal(t, "database restarted", sd.restarted(t), "db.service")

	// With the database left running, the app is restarted on its own.
	p.deploy(t)
	equal(t, "database unchanged", sd.restarted(t), "app.service")
}

// A service that systemd restarted with its dependency but that didn't come
// up is restarted by the deploy.
func TestQuadletRestartedWithDependencyButFailed(t *testing.T) {
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)
	sd.set(t, "requiredby-db.service", "app.service")
	sd.set(t, "fails-app.service", "")
	sd.set(t, "active-app.service", "active")
	sd.set(t, "inv-app.service", "running-before")

	p.deploy(t)
	equal(t, "app failed with the database", sd.restarted(t), "db.service", "app.service")
}

// After each restart the deploy waits for systemd's queued jobs to finish
// before it reads the next service's state.
func TestQuadletWaitsForQueuedJobs(t *testing.T) {
	defer func(p time.Duration) { settlePoll = p }(settlePoll)
	settlePoll = time.Millisecond
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)
	sd.set(t, "jobs", "12 app.service start waiting\n13 app.service start running")

	p.deploy(t)
	// Two lines of queued jobs, then an empty answer, after the database's
	// restart; one empty answer after the app's.
	if n := sd.calls(t, "list-jobs"); n != 4 {
		t.Errorf("list-jobs asked %d times, want 4", n)
	}
}

func TestQuadletWaitForJobsIsBounded(t *testing.T) {
	defer func(p, d time.Duration) { settlePoll, settleTimeout = p, d }(settlePoll, settleTimeout)
	settlePoll, settleTimeout = time.Millisecond, 20*time.Millisecond
	sd := newFakeSystemd(t)
	p := newQuadletProject(t)
	sd.set(t, "jobs-forever", "")

	start := time.Now()
	p.deploy(t)
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("deploy took %v with jobs that never finish", took)
	}
	equal(t, "restarts", sd.restarted(t), "db.service", "app.service")
}
