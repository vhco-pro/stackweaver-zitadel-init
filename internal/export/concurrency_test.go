// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

//go:build unix

package export

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/dirlock"
	"golang.org/x/sys/unix"
)

// replaceFile gives dir/name a new inode at 0644, as an atomic writer that kept the old mode does.
func replaceFile(t *testing.T, dir, name, content string) {
	t.Helper()
	next := writeFile(t, dir, name+".next", content, 0o644)
	must(t, os.Rename(next, filepath.Join(dir, name)))
}

func (in *install) outputs() []string {
	return []string{
		filepath.Join(in.api, "generated.env"), filepath.Join(in.launcher, "hosted.env"), filepath.Join(in.githubApp, keyFile),
	}
}

// Another process may replace, change or link a file between the check and the end of the run. The
// first time, the step starts over and protects the file that is there now.
func TestRun_StartsOverWhenAFileChanges(t *testing.T) {
	changed := completeEnv()
	changed["STACKWEAVER_HOSTED_SECRET"] = "rotated"
	for name, change := range map[string]func(t *testing.T, in *install){
		".env is replaced": func(t *testing.T, in *install) {
			must(t, os.Rename(filepath.Join(in.dir, ".env"), filepath.Join(t.TempDir(), "old")))
			in.writeEnv(t, changed)
		},
		"a file that is not copied is replaced": func(t *testing.T, in *install) {
			replaceFile(t, in.dir, "garage.toml", "new\n")
		},
		"a file is opened up again": func(t *testing.T, in *install) {
			must(t, os.Chmod(filepath.Join(in.dir, "vcs.env"), 0o640)) //nolint:gosec // the mode the case needs
		},
		"a missing file appears": func(t *testing.T, in *install) {
			writeFile(t, in.dir, "oidc.env", "OIDC_SIGNING_KEY=x\n", 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := newInstall(t)
			must(t, os.Remove(filepath.Join(in.dir, "oidc.env")))
			done := false
			in.beforeRename = func(string) error {
				if !done {
					done = true
					change(t, in)
				}
				return nil
			}
			must(t, Run(in.config()))
			for name, mode := range modes(t, in.dir) {
				if mode != 0o600 {
					t.Errorf("%s has mode %o after the run, want 600", name, mode)
				}
			}
			if name == ".env is replaced" {
				if got := read(t, filepath.Join(in.launcher, "hosted.env")); got != "STACKWEAVER_HOSTED_SECRET=rotated\n" {
					t.Errorf("hosted.env = %q, want the value of the .env that is there now", got)
				}
			}
		})
	}
}

func TestRun_StopsWhenAFileKeepsChanging(t *testing.T) {
	in := newInstall(t)
	runs := 0
	in.beforeRename = func(to string) error {
		if filepath.Base(to) == "generated.env" {
			runs++
			replaceFile(t, in.dir, "sso.env", "A=1\n")
		}
		return nil
	}
	err := Run(in.config())
	if err == nil || !strings.Contains(err.Error(), "sso.env") {
		t.Fatalf("error = %v, want one that names sso.env", err)
	}
	if runs != 2 {
		t.Errorf("the step ran %d times, want 2", runs)
	}
}

// A second link made during the run is refused by the second attempt, and the shared file is not
// changed.
func TestRun_RefusesALinkMadeDuringTheRun(t *testing.T) {
	in := newInstall(t)
	other := filepath.Join(t.TempDir(), "other")
	in.beforeRename = func(string) error {
		if _, err := os.Lstat(other); err == nil {
			return nil
		}
		return os.Link(filepath.Join(in.dir, "vcs.env"), other)
	}
	if err := Run(in.config()); err == nil || !strings.Contains(err.Error(), "vcs.env") {
		t.Fatalf("error = %v, want one that names vcs.env", err)
	}
	if mode, _, _ := statOf(t, other); mode != 0o644 {
		t.Errorf("the linked file's mode = %o, want 644", mode)
	}
}

func holdLock(t *testing.T, dir string) (release func()) {
	t.Helper()
	d, err := os.Open(dir) //nolint:gosec // a directory of this test
	must(t, err)
	must(t, unix.Flock(int(d.Fd()), unix.LOCK_EX)) //nolint:gosec // a descriptor fits an int
	return func() { _ = d.Close() }
}

func TestRun_StopsWhileAnotherRunHoldsTheLock(t *testing.T) {
	in := newInstall(t)
	defer holdLock(t, in.api)()
	cfg := in.config()
	cfg.lockWait = 20 * time.Millisecond
	if err := Run(cfg); err == nil || !strings.Contains(err.Error(), "another") {
		t.Fatalf("error = %v, want one about another run", err)
	}
	in.requireOutputsEmpty(t)
	if mode, _, _ := statOf(t, filepath.Join(in.dir, ".env")); mode != 0o644 {
		t.Errorf(".env has mode %o, want 644", mode)
	}
}

func TestRun_WaitsForAnotherRun(t *testing.T) {
	in := newInstall(t)
	release := holdLock(t, in.api)
	result := make(chan error, 1)
	go func() { result <- Run(in.config()) }()
	select {
	case err := <-result:
		t.Fatalf("Run ended (%v) while another run held the lock", err)
	case <-time.After(150 * time.Millisecond):
	}
	release()
	select {
	case err := <-result:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not continue after the lock was free")
	}
}

// The next run clears what a killed one left, also when that next run then refuses its inputs.
func TestRun_ClearsLeftoversOfAKilledRun(t *testing.T) {
	for _, refused := range []bool{false, true} {
		in := newInstall(t)
		for _, dir := range []string{in.api, in.launcher, in.githubApp} {
			writeFile(t, dir, ".export-generated.env-123", "secret of a killed run", 0o400)
		}
		if refused {
			must(t, os.Remove(filepath.Join(in.dir, ".env")))
			if Run(in.config()) == nil {
				t.Fatal("Run succeeded without .env")
			}
			in.requireOutputsEmpty(t)
			continue
		}
		must(t, Run(in.config()))
		for _, p := range in.outputs() {
			if got := modes(t, filepath.Dir(p)); len(got) != 1 {
				t.Errorf("%s holds %v, want the output alone", filepath.Dir(p), got)
			}
		}
	}
}

// After the first output has been published there is no way back: the outputs are of two runs until
// the step runs again. Each is whole, nothing else is left, and the next run completes the set.
func TestRun_AFailureAfterTheFirstOutput(t *testing.T) {
	in := newInstall(t)
	must(t, Run(in.config()))
	outputs := in.outputs()
	oldHosted, oldKey := read(t, outputs[1]), read(t, outputs[2])

	env := completeEnv()
	for name := range env {
		env[name] = "changed"
	}
	in.writeEnv(t, env)
	replaceFile(t, in.dir, keyFile, "new key\n")
	failure := errors.New("the second rename failed")
	in.beforeRename = func(to string) error {
		if to == outputs[1] {
			return failure
		}
		return nil
	}
	if err := Run(in.config()); !errors.Is(err, failure) {
		t.Fatalf("error = %v, want the second rename's", err)
	}
	for i, want := range []string{wantFile(GeneratedNames, env), oldHosted, oldKey} {
		if got := read(t, outputs[i]); got != want {
			t.Errorf("%s = %q, want %q", outputs[i], got, want)
		}
		if got := modes(t, filepath.Dir(outputs[i])); len(got) != 1 {
			t.Errorf("%s holds %v, want no staging file", filepath.Dir(outputs[i]), got)
		}
	}
	if mode, _, _ := statOf(t, filepath.Join(in.dir, ".env")); mode != 0o644 {
		t.Errorf(".env has mode %o after a failed run, want 644", mode)
	}

	in.beforeRename = nil
	must(t, Run(in.config()))
	for i, want := range []string{wantFile(GeneratedNames, env), wantFile(LauncherNames, env), "new key\n"} {
		if got := read(t, outputs[i]); got != want {
			t.Errorf("after the next run %s = %q, want %q", outputs[i], got, want)
		}
	}
}

// The writer of .env takes the lock of the install directory, so this step does as well.
func TestRun_WaitsForTheWriterOfEnv(t *testing.T) {
	in := newInstall(t)
	release := holdLock(t, in.dir)
	cfg := in.config()
	cfg.lockWait = 20 * time.Millisecond
	if err := Run(cfg); err == nil || !strings.Contains(err.Error(), in.dir) {
		t.Fatalf("error = %v, want one that names the locked directory", err)
	}
	in.requireOutputsEmpty(t)

	result := make(chan error, 1)
	go func() { result <- Run(in.config()) }()
	time.Sleep(100 * time.Millisecond)
	env := completeEnv()
	env["STACKWEAVER_HOSTED_SECRET"] = "written meanwhile"
	in.writeEnv(t, env)
	release()
	must(t, <-result)
	if got := read(t, in.outputs()[1]); got != wantFile(LauncherNames, env) {
		t.Errorf("hosted.env = %q, want the value written before the lock was free", got)
	}
}

// Until the first output is replaced the step can still refuse, so it looks at its inputs once
// more right before that: a file changed since it was read is never published.
func TestRun_ChecksTheInputsBeforeTheFirstOutput(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, in *install, attempt int){
		".env is replaced": func(t *testing.T, in *install, _ int) {
			replaceFile(t, in.dir, ".env", wantFile(GeneratedNames, completeEnv()))
		},
		".env is written in place": func(t *testing.T, in *install, attempt int) {
			env := completeEnv()
			env["STACKWEAVER_HOSTED_SECRET"] = strings.Repeat("x", attempt)
			in.writeEnv(t, env)
		},
		"the GitHub App key disappears and comes back": func(t *testing.T, in *install, attempt int) {
			if attempt == 1 {
				must(t, os.Remove(filepath.Join(in.dir, keyFile)))
			} else {
				writeFile(t, in.dir, keyFile, "key\n", 0o600)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := newInstall(t)
			published := false
			in.beforeRename = func(string) error { published = true; return nil }
			cfg := in.config()
			chown, staged := cfg.chown, 0
			cfg.chown = func(f *os.File, uid, gid int) error { // every output is staged after the inputs were read
				if strings.Contains(f.Name(), "hosted.env") {
					staged++
					change(t, in, staged)
				}
				return chown(f, uid, gid)
			}
			err := Run(cfg)
			if !errors.Is(err, errChanged) {
				t.Fatalf("error = %v, want one about a changed file", err)
			}
			if published || staged != 2 {
				t.Errorf("published = %v after %d attempts, want nothing published in 2", published, staged)
			}
			in.requireOutputsEmpty(t)
		})
	}
}

// An install directory that cannot be locked is named in a warning; a volume that cannot be stops
// the step.
func TestRun_WithoutLockSupport(t *testing.T) {
	orig := lockDir
	defer func() { lockDir = orig }()
	for _, volume := range []bool{false, true} {
		in := newInstall(t)
		lockDir = func(dir string, wait time.Duration) (func(), error) {
			if (dir == in.api) == volume {
				return nil, dirlock.ErrUnsupported
			}
			return orig(dir, wait)
		}
		err := Run(in.config())
		if volume {
			if !errors.Is(err, dirlock.ErrUnsupported) {
				t.Errorf("the volume: error = %v, want the lock's", err)
			}
			in.requireOutputsEmpty(t)
			continue
		}
		must(t, err)
		if !strings.Contains(in.warnings.String(), dirlock.ErrUnsupported.Error()) {
			t.Errorf("warnings = %q, want one about the lock", in.warnings.String())
		}
	}
}
