package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alex-savin/steward/internal/config"
	"github.com/alex-savin/steward/internal/execx"
)

// A deploy restarts the services the project ships, but leaves a dependency
// (the manifest's `dependencies:`, such as a database) running when nothing it
// is built from has changed, the way `docker compose up -d` leaves an unchanged
// service alone. Restarting a database on every deploy costs a reconnect for
// everything on it, and systemd restarts every unit that has Requires= (or
// BindsTo=, PartOf=) on it too, so the app came up twice: once with its
// dependency, and again when its own turn came, cutting short the first start.
//
// A restart that systemd carries over to the units needing the restarted one
// counts as theirs: a service that has started again since the deploy began
// restarting is not restarted a second time.

// settleTimeout bounds the wait for systemd to finish the restarts it carried
// over from one service to the units that need it; settlePoll is how often the
// wait asks.
var (
	settleTimeout = 3 * time.Minute
	settlePoll    = 250 * time.Millisecond
)

// quadletService is one service a quadlet file generates.
type quadletService struct {
	unit       string // the quadlet file, e.g. database.container
	name       string // the systemd service, e.g. database.service
	dependency bool   // named in the manifest's dependencies
}

// unitState is what systemd reports of a service.
type unitState struct {
	active     string // ActiveState: active, inactive, failed, activating, ...
	invocation string // InvocationID: changes each time the service starts
}

// restart brings the generated services up to the checkout, dependencies
// marked start_first ahead of the rest. files are the checkout's quadlet files.
func (s *quadletStack) restart(ctx context.Context, files []string) error {
	services := s.services(basenames(files))
	names := make([]string, 0, len(services))
	for _, svc := range services {
		names = append(names, svc.name)
	}

	// Each service's invocation before anything restarts, to tell which ones
	// systemd has restarted along with a dependency.
	before := make(map[string]string, len(services))
	for _, svc := range services {
		before[svc.name] = s.unitState(ctx, svc.name).invocation
	}

	last := s.dependencyFingerprints()
	next := make(map[string]string)
	for _, svc := range services {
		st := s.unitState(ctx, svc.name)
		if svc.dependency {
			fp, err := s.fingerprint(svc.unit, files)
			if err != nil {
				return err
			}
			next[svc.name] = fp
			if st.active == "active" && last[svc.name] == fp {
				s.log.Info("dependency unchanged; left running", "unit", svc.name)
				continue
			}
		}
		if was := before[svc.name]; was != "" && st.invocation != was && st.active == "active" {
			s.log.Info("restarted with a dependency; not restarting again", "unit", svc.name)
			continue
		}
		s.log.Info("restarting service", "unit", svc.name)
		if _, err := execx.Run(ctx, "", s.env, "systemctl", "--user", "restart", svc.name); err != nil {
			return fmt.Errorf("restart %s: %w", svc.name, err)
		}
		s.settle(ctx, names)
	}
	if err := s.recordDependencyFingerprints(next); err != nil {
		s.log.Warn("could not record the dependencies' fingerprints", "error", err)
	}
	return nil
}

// services derives the systemd services from unit file names, dependencies
// marked start_first ahead of the rest.
func (s *quadletStack) services(unitNames []string) []quadletService {
	var first, rest []quadletService
	for _, u := range unitNames {
		name := serviceFor(u)
		if name == "" {
			continue
		}
		base := strings.TrimSuffix(u, filepath.Ext(u))
		svc := quadletService{unit: u, name: name, dependency: s.isDependency(base)}
		if s.isStartFirst(base) {
			first = append(first, svc)
		} else {
			rest = append(rest, svc)
		}
	}
	return append(first, rest...)
}

func (s *quadletStack) isDependency(unitName string) bool {
	return slices.ContainsFunc(s.deps, func(d config.Dependency) bool { return d.Name == unitName })
}

// unitState asks systemd for a service's state. An error leaves it empty,
// which reads as not running: the service is restarted, as it always was.
func (s *quadletStack) unitState(ctx context.Context, svc string) unitState {
	out, err := execx.Run(ctx, "", s.env, "systemctl", "--user", "show",
		"--property=ActiveState", "--property=InvocationID", svc)
	var st unitState
	if err != nil {
		return st
	}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "ActiveState":
			st.active = v
		case "InvocationID":
			st.invocation = v
		}
	}
	return st
}

// settle waits until systemd has no job queued for any of the project's
// services. systemctl restart returns once the named service is up, before
// the restarts it set off in the units that need it have finished; the next
// service's state is read only after those are done.
func (s *quadletStack) settle(ctx context.Context, services []string) {
	deadline := time.Now().Add(settleTimeout)
	args := append([]string{"--user", "list-jobs", "--no-legend", "--no-pager"}, services...)
	for {
		out, err := execx.Run(ctx, "", s.env, "systemctl", args...)
		if err != nil {
			return
		}
		if pending := strings.TrimSpace(out); pending == "" || strings.HasPrefix(pending, "No jobs") {
			return
		}
		if time.Now().After(deadline) {
			s.log.Warn("systemd jobs still queued; going on", "after", settleTimeout)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(settlePoll):
		}
	}
}

// fingerprint digests what a dependency's service is built from: its own
// quadlet file, every quadlet file that isn't another container's (networks,
// volumes, pods, images and builds, which it may use), and the secrets the
// manifest decrypts into the checkout.
func (s *quadletStack) fingerprint(unit string, files []string) (string, error) {
	h := sha256.New()
	add := func(name string, data []byte) {
		h.Write([]byte(name + "\x00" + strconv.Itoa(len(data)) + "\x00"))
		h.Write(data)
	}
	for _, f := range files {
		base := filepath.Base(f)
		if ext := filepath.Ext(base); base != unit && (ext == ".container" || ext == ".kube") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		add("quadlet/"+base, data)
	}
	for _, rel := range s.secrets {
		data, err := os.ReadFile(filepath.Join(s.workdir, rel))
		if errors.Is(err, fs.ErrNotExist) {
			add("secret/"+rel+"/missing", nil)
			continue
		}
		if err != nil {
			return "", err
		}
		add("secret/"+rel, data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fingerprintsFile records, for each dependency's service, the fingerprint of
// what it last ran from. Like the ownership file, its name is not a unit kind.
func (s *quadletStack) fingerprintsFile() string {
	return filepath.Join(s.installDir, "."+s.project+".steward-dependencies.json")
}

// dependencyFingerprints returns the fingerprints the last deploy recorded
// (empty when none or unreadable, so every dependency restarts).
func (s *quadletStack) dependencyFingerprints() map[string]string {
	fps := map[string]string{}
	b, err := os.ReadFile(s.fingerprintsFile())
	if err != nil {
		return fps
	}
	if err := json.Unmarshal(b, &fps); err != nil {
		return map[string]string{}
	}
	return fps
}

func (s *quadletStack) recordDependencyFingerprints(fps map[string]string) error {
	b, err := json.Marshal(fps)
	if err != nil {
		return err
	}
	return os.WriteFile(s.fingerprintsFile(), b, 0o644)
}
