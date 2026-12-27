// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

//go:build unix

package export

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// secretFiles are the files of the install directory the step tightens, as the guide names them.
var secretFiles = []string{
	".env", "sso.env", "vcs.env", "oidc.env", "registry-auth.json",
	"zitadel-init-steps.yaml", "garage.toml", "github-app-private-key.pem",
}

const keyFile = "github-app-private-key.pem"

// install is an install directory with every named file at 0644, and the three output directories.
type install struct {
	dir, api, launcher, githubApp string
	warnings                      bytes.Buffer
	chowns                        map[string]string // output name -> uid:gid
	renameErr                     error
	beforeRename                  func(to string) error // runs before each output is replaced
}

func newInstall(t *testing.T) *install {
	t.Helper()
	for _, name := range append(slices.Clone(GeneratedNames), "AZURE_AD_CLIENT_ID", "OIDC_IDP_CLIENT_ID") {
		t.Setenv(name, "") // restores the variable after the test
		must(t, os.Unsetenv(name))
	}
	in := &install{dir: t.TempDir(), api: t.TempDir(), launcher: t.TempDir(), githubApp: t.TempDir(), chowns: map[string]string{}}
	in.writeEnv(t, completeEnv())
	for _, name := range secretFiles[1:] {
		writeFile(t, in.dir, name, "content of "+name+"\n", 0o644)
	}
	return in
}

func (in *install) config() Config {
	return Config{
		InstallDir: in.dir, APIDir: in.api, LauncherDir: in.launcher, GitHubAppDir: in.githubApp,
		Warnings: &in.warnings,
		chown: func(f *os.File, uid, gid int) error {
			// A staging file is named .export-<output>-<random>.
			name := strings.TrimPrefix(filepath.Base(f.Name()), ".export-")
			in.chowns[name[:max(0, strings.LastIndex(name, "-"))]] = fmt.Sprintf("%d:%d", uid, gid)
			return nil
		},
		rename: func(from, to string) error {
			if in.renameErr != nil {
				return in.renameErr
			}
			if in.beforeRename != nil {
				if err := in.beforeRename(to); err != nil {
					return err
				}
			}
			return os.Rename(from, to)
		},
	}
}

func completeEnv() map[string]string {
	env := map[string]string{"POSTGRES_PASSWORD": "not exported"}
	for _, name := range GeneratedNames {
		env[name] = "value-of-" + name
	}
	return env
}

func (in *install) writeEnv(t *testing.T, env map[string]string) {
	t.Helper()
	lines := []string{"# generated", ""}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		lines = append(lines, name+"="+env[name])
	}
	writeFile(t, in.dir, ".env", strings.Join(lines, "\n")+"\n", 0o644)
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // a path of this test
	must(t, err)
	return string(b)
}

func wantFile(names []string, env map[string]string) string {
	var b strings.Builder
	for _, name := range names {
		b.WriteString(name + "=" + env[name] + "\n")
	}
	return b.String()
}

// modes returns the mode of every entry of dir.
func modes(t *testing.T, dir string) map[string]fs.FileMode {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	got := map[string]fs.FileMode{}
	for _, e := range entries {
		info, err := e.Info()
		must(t, err)
		got[e.Name()] = info.Mode()
	}
	return got
}

func (in *install) requireOutputsEmpty(t *testing.T) {
	t.Helper()
	for _, dir := range []string{in.api, in.launcher, in.githubApp} {
		if got := modes(t, dir); len(got) != 0 {
			t.Errorf("%s holds %v, want nothing", dir, slices.Sorted(maps.Keys(got)))
		}
	}
}

// refused runs the step, which must fail with a message that contains each of wants, and have
// written and changed nothing.
func (in *install) refused(t *testing.T, wants ...string) {
	t.Helper()
	before := modes(t, in.dir)
	err := Run(in.config())
	if err == nil {
		t.Fatal("Run succeeded, want an error")
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "value-of-") {
		t.Errorf("error %q holds a value", err)
	}
	in.requireOutputsEmpty(t)
	if after := modes(t, in.dir); !maps.Equal(before, after) {
		t.Errorf("modes changed from %v to %v", before, after)
	}
}

func TestRun_WritesEachReaderItsFile(t *testing.T) {
	in := newInstall(t)
	must(t, Run(in.config()))

	for _, tt := range []struct{ dir, file, content, owner string }{
		{in.api, "generated.env", wantFile(GeneratedNames, completeEnv()), "1001:1001"},
		{in.launcher, "hosted.env", wantFile(LauncherNames, completeEnv()), "0:0"},
		{in.githubApp, keyFile, "content of " + keyFile + "\n", "1001:1001"},
	} {
		if got := modes(t, tt.dir); len(got) != 1 || got[tt.file] != 0o400 {
			t.Errorf("%s: directory holds %v, want that file alone at 0400", tt.file, got)
		}
		if got := read(t, filepath.Join(tt.dir, tt.file)); got != tt.content {
			t.Errorf("%s = %q, want %q", tt.file, got, tt.content)
		}
		if got := in.chowns[tt.file]; got != tt.owner {
			t.Errorf("%s was given to %q, want %s", tt.file, got, tt.owner)
		}
		info, err := os.Stat(tt.dir)
		must(t, err)
		if info.Mode().Perm() != 0o711 {
			t.Errorf("%s: directory mode = %o, want 711", tt.file, info.Mode().Perm())
		}
	}
	for name, mode := range modes(t, in.dir) {
		if mode != 0o600 {
			t.Errorf("%s has mode %o, want 600", name, mode)
		}
	}
	if in.warnings.Len() != 0 {
		t.Errorf("warnings: %s", in.warnings.String())
	}
}

func TestRun_CreatesTheOutputDirectories(t *testing.T) {
	in := newInstall(t)
	base := t.TempDir()
	in.api, in.launcher, in.githubApp = filepath.Join(base, "run", "api"), filepath.Join(base, "run", "launcher"), filepath.Join(base, "run", "github-app")
	must(t, Run(in.config()))
	if got := read(t, filepath.Join(in.launcher, "hosted.env")); got != wantFile(LauncherNames, completeEnv()) {
		t.Errorf("hosted.env = %q", got)
	}
}

// The value a service gets is the one the API's own loader takes from .env today.
func TestRun_ReadsEnvAsTheLoaderDoes(t *testing.T) {
	in := newInstall(t)
	env := completeEnv()
	delete(env, "STACKWEAVER_HOSTED_SECRET")
	in.writeEnv(t, env)
	path := filepath.Join(in.dir, ".env")
	must(t, os.WriteFile(path, []byte(read(t, path)+
		"#STACKWEAVER_HOSTED_SECRET=commented\nSTACKWEAVER_HOSTED_SECRET=first\n"+
		"export STACKWEAVER_HOSTED_SECRET = \"a=b c\" \r\nSTACKWEAVER_HOSTED_SECRET=\n"), 0o600))
	must(t, Run(in.config()))
	if got := read(t, filepath.Join(in.launcher, "hosted.env")); got != "STACKWEAVER_HOSTED_SECRET=\"a=b c\"\n" {
		t.Errorf("hosted.env = %q, want the last value that is not empty, as it is quoted in .env", got)
	}
}

func TestRun_RefusesAMissingOrEmptyValue(t *testing.T) {
	for _, name := range GeneratedNames {
		if slices.Contains(SingleSignOnNames, name) {
			continue
		}
		for _, state := range []string{"missing", "empty", "empty in quotes"} {
			t.Run(name+" "+state, func(t *testing.T) {
				in := newInstall(t)
				t.Setenv(name, "stale value of the container")
				env := completeEnv()
				switch state {
				case "missing":
					delete(env, name)
				case "empty":
					env[name] = ""
				default:
					env[name] = `""`
				}
				in.writeEnv(t, env)
				in.refused(t, name)
			})
		}
	}
}

func TestRun_RefusesWithoutEnv(t *testing.T) {
	in := newInstall(t)
	must(t, os.Remove(filepath.Join(in.dir, ".env")))
	in.refused(t, ".env")
}

// zitadel-init creates the webhook keys only with an external identity provider, so a default
// install has none.
func TestRun_WebhookKeysWithoutSingleSignOn(t *testing.T) {
	for _, state := range []string{"missing", "empty"} {
		t.Run(state, func(t *testing.T) {
			in := newInstall(t)
			writeFile(t, in.dir, "sso.env", "AZURE_AD_CLIENT_ID=\n#OIDC_IDP_CLIENT_ID=commented\n", 0o644)
			env := completeEnv()
			for _, name := range SingleSignOnNames {
				env[name] = ""
			}
			want := wantFile(GeneratedNames, env)
			if state == "missing" {
				for _, name := range SingleSignOnNames {
					delete(env, name)
				}
			}
			in.writeEnv(t, env)
			must(t, Run(in.config()))
			if got := read(t, filepath.Join(in.api, "generated.env")); got != want {
				t.Errorf("generated.env = %q, want %q", got, want)
			}
		})
	}
}

func TestRun_RefusesAMissingWebhookKeyWithSingleSignOn(t *testing.T) {
	configure := map[string]func(t *testing.T, in *install, client string, env map[string]string){
		"sso.env": func(t *testing.T, in *install, client string, _ map[string]string) {
			writeFile(t, in.dir, "sso.env", client+"=an-id\n", 0o644)
		},
		".env": func(_ *testing.T, _ *install, client string, env map[string]string) { env[client] = "an-id" },
		"the environment": func(t *testing.T, _ *install, client string, _ map[string]string) {
			t.Setenv(client, "an-id")
		},
	}
	for where, set := range configure {
		for _, client := range []string{"AZURE_AD_CLIENT_ID", "OIDC_IDP_CLIENT_ID"} {
			for _, name := range SingleSignOnNames {
				t.Run(fmt.Sprintf("%s in %s, %s", client, where, name), func(t *testing.T) {
					in := newInstall(t)
					env := completeEnv()
					env[name] = ""
					set(t, in, client, env)
					in.writeEnv(t, env)
					in.refused(t, name, "run zitadel-init again")
				})
			}
		}
	}
}

func TestRun_FollowsTheGitHubAppKey(t *testing.T) {
	in := newInstall(t)
	must(t, Run(in.config()))
	must(t, os.Remove(filepath.Join(in.dir, keyFile)))
	must(t, Run(in.config()))
	if got := modes(t, in.githubApp); len(got) != 0 {
		t.Errorf("the key's copy is still there: %v", got)
	}
}

func TestRun_RefusesWhatIsNotAPlainFile(t *testing.T) {
	for _, name := range secretFiles {
		for _, refusal := range refusals {
			t.Run(name+" is "+refusal.name, func(t *testing.T) {
				in := newInstall(t)
				must(t, os.Remove(filepath.Join(in.dir, name)))
				target := refusal.place(t, in.dir, name, t.TempDir())
				var content string
				var mode fs.FileMode
				if target != "" {
					content = read(t, target)
					mode, _, _ = statOf(t, target)
				}

				in.refused(t, name)

				if target != "" {
					if got := read(t, target); got != content {
						t.Errorf("the target's content changed to %q", got)
					}
					if got, _, _ := statOf(t, target); got != mode {
						t.Errorf("the target's mode changed from %o to %o", mode, got)
					}
				}
			})
		}
	}
}

func TestRun_LeavesOtherFilesAlone(t *testing.T) {
	in := newInstall(t)
	notes := writeFile(t, in.dir, "notes.txt", "notes\n", 0o644)
	must(t, Run(in.config()))
	if mode, _, _ := statOf(t, notes); mode != 0o644 || read(t, notes) != "notes\n" {
		t.Errorf("notes.txt changed, mode %o", mode)
	}
}

func TestRun_AChangedValueReachesItsReader(t *testing.T) {
	in := newInstall(t)
	must(t, Run(in.config()))
	hosted := read(t, filepath.Join(in.launcher, "hosted.env"))

	env := completeEnv()
	env["ZITADEL_API_CLIENT_ID"] = "changed"
	in.writeEnv(t, env)
	must(t, Run(in.config()))
	if got := read(t, filepath.Join(in.api, "generated.env")); got != wantFile(GeneratedNames, env) {
		t.Errorf("generated.env = %q, want the changed value", got)
	}
	if got := read(t, filepath.Join(in.launcher, "hosted.env")); got != hosted {
		t.Errorf("hosted.env changed to %q", got)
	}
}

func TestRun_AFailedRenameKeepsThePreviousOutput(t *testing.T) {
	in := newInstall(t)
	must(t, Run(in.config()))
	paths := []string{
		filepath.Join(in.api, "generated.env"), filepath.Join(in.launcher, "hosted.env"), filepath.Join(in.githubApp, keyFile),
	}
	before := map[string]string{}
	for _, p := range paths {
		before[p] = read(t, p)
	}

	env := completeEnv()
	for name := range env {
		env[name] = "changed"
	}
	in.writeEnv(t, env)
	in.renameErr = errors.New("the rename failed")
	if err := Run(in.config()); !errors.Is(err, in.renameErr) {
		t.Fatalf("error = %v, want the rename's", err)
	}
	for _, p := range paths {
		if got := read(t, p); got != before[p] {
			t.Errorf("%s changed to %q", p, got)
		}
		if entries := modes(t, filepath.Dir(p)); len(entries) != 1 {
			t.Errorf("%s holds %v, want no temporary file", filepath.Dir(p), entries)
		}
	}
	if mode, _, _ := statOf(t, filepath.Join(in.dir, ".env")); mode != 0o644 {
		t.Errorf(".env has mode %o after a failed run, want 644", mode)
	}
}

// Only root can give files away, so this case runs in a container: build the test binary with
// `go test -c` and run it as root with -test.run AsRoot.
func TestRun_AsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to other users")
	}
	const operator, stranger = 4321, 5432
	in := newInstall(t)
	must(t, os.Chown(in.dir, operator, operator))
	for _, name := range secretFiles {
		must(t, os.Chown(filepath.Join(in.dir, name), operator, operator))
	}
	for name, mode := range map[string]os.FileMode{"sso.env": 0o640, "vcs.env": 0o444, "oidc.env": 0o400} {
		must(t, os.Chmod(filepath.Join(in.dir, name), mode))
	}
	must(t, os.Chown(filepath.Join(in.dir, "garage.toml"), stranger, stranger))

	cfg := in.config()
	cfg.chown = nil // the real one
	must(t, Run(cfg))

	for name, want := range map[string]os.FileMode{
		".env": 0o600, "sso.env": 0o600, "vcs.env": 0o400, "oidc.env": 0o400, "registry-auth.json": 0o600,
		"zitadel-init-steps.yaml": 0o600, keyFile: 0o600, "garage.toml": 0o644,
	} {
		owner := uint32(operator)
		if name == "garage.toml" {
			owner = stranger
		}
		if mode, uid, gid := statOf(t, filepath.Join(in.dir, name)); mode != want || uid != owner || gid != owner {
			t.Errorf("%s is %o %d:%d, want %o %d:%d", name, mode, uid, gid, want, owner, owner)
		}
	}
	if got := in.warnings.String(); !strings.Contains(got, "garage.toml") || strings.Count(got, "\n") != 1 {
		t.Errorf("warnings = %q, want one that names garage.toml", got)
	}
	for path, owner := range map[string]uint32{
		filepath.Join(in.api, "generated.env"): APIUser, filepath.Join(in.launcher, "hosted.env"): 0, filepath.Join(in.githubApp, keyFile): APIUser,
	} {
		if mode, uid, gid := statOf(t, path); mode != 0o400 || uid != owner || gid != owner {
			t.Errorf("%s is %o %d:%d, want 400 %d:%d", path, mode, uid, gid, owner, owner)
		}
	}
}
