// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

//go:build unix

package export

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/dirlock"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/envfile"
)

const (
	// stagingPrefix starts the name of a file that is still being written into a volume.
	stagingPrefix = ".export-"

	envFile          = ".env"
	singleSignOnFile = "sso.env"
	githubAppKeyFile = "github-app-private-key.pem"
)

// inputNames are the files of the install directory that hold secrets. Garage and Zitadel read
// garage.toml and zitadel-init-steps.yaml as root, so an owner-only mode does not stop them.
var inputNames = []string{
	envFile,
	singleSignOnFile,
	"vcs.env",
	"oidc.env",
	"registry-auth.json",
	"zitadel-init-steps.yaml",
	"garage.toml",
	githubAppKeyFile,
}

// identityProviderNames are the settings that make zitadel-init register an external identity
// provider, and with it the webhooks SingleSignOnNames sign.
var identityProviderNames = []string{"AZURE_AD_CLIENT_ID", "OIDC_IDP_CLIENT_ID"}

// Config names the directories of one run.
type Config struct {
	// InstallDir is the directory that holds docker-compose.yml and .env.
	InstallDir string
	// APIDir, LauncherDir and GitHubAppDir are the volumes of the generated values, the hosted
	// launcher secret and the GitHub App key.
	APIDir, LauncherDir, GitHubAppDir string
	// Warnings receives a line for each file left as it is.
	Warnings io.Writer

	chown    func(f *os.File, uid, gid int) error // nil means (*os.File).Chown
	rename   func(from, to string) error          // nil means os.Rename
	lockWait time.Duration                        // 0 means dirlock.DefaultWait
}

// lockDir is dirlock.Acquire, replaceable in tests by one of a file system without locks.
var lockDir = dirlock.Acquire

// errChanged reports that the install directory is not as this step checked it.
var errChanged = errors.New("the install directory changed while this step ran")

// input is an open, checked file of the install directory.
type input struct {
	file *os.File
	info os.FileInfo
	mode fs.FileMode // the permissions the file must have now
}

// check returns errChanged unless name still leads to the checked file, with one link, the expected
// mode and the size and modification time it had when it was opened.
func (in input) check(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("%w: looking at %s again: %w", errChanged, name, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !ok || !os.SameFile(info, in.info):
		return fmt.Errorf("%w: %s is another file now", errChanged, name)
	case st.Nlink != 1:
		return fmt.Errorf("%w: %s has %d hard links now", errChanged, name, st.Nlink)
	case info.Size() != in.info.Size() || !info.ModTime().Equal(in.info.ModTime()):
		return fmt.Errorf("%w: %s was written to", errChanged, name)
	case info.Mode().Perm() != in.mode:
		return fmt.Errorf("%w: %s has mode %04o, not %04o", errChanged, name, info.Mode().Perm(), in.mode)
	}
	return nil
}

// output is a file to write into one of the volumes. A nil content removes the file.
type output struct {
	dir, name string
	owner     int
	content   []byte
	staged    string // the path of the complete new version, before it is renamed
}

func (o output) path() string { return filepath.Join(o.dir, o.name) }

// Run copies what the services read from files into their volumes, and then removes group and
// other access from the install directory's secret files.
//
// Every input is checked before anything is written, and every output is prepared before the
// first one replaces its previous version. Right before that the inputs are checked again. So a
// refusal leaves files, modes and volumes as they were. A failure between two replacements leaves outputs of two runs, each of them whole; the next
// run completes the set.
//
// One run works at a time, and zitadel-init does not write .env during it. When a file of the install directory changes during the run, the step
// starts over once and then gives up. It promises nothing beyond its last look: whoever may write
// to the directory can replace a file, or open it to others, right after it.
func Run(cfg Config) error {
	if cfg.chown == nil {
		cfg.chown = (*os.File).Chown
	}
	if cfg.rename == nil {
		cfg.rename = os.Rename
	}
	if cfg.lockWait == 0 {
		cfg.lockWait = dirlock.DefaultWait
	}

	unlock, lockWarning, err := lock(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	if err := removeLeftovers(cfg.APIDir, cfg.LauncherDir, cfg.GitHubAppDir); err != nil {
		return err
	}

	warnings, err := export(cfg)
	if errors.Is(err, errChanged) {
		if warnings, err = export(cfg); errors.Is(err, errChanged) {
			err = fmt.Errorf("%w; this was the second attempt, so stop what writes to the install directory and run this step again", err)
		}
	}
	if lockWarning != "" {
		warnings = append([]string{lockWarning}, warnings...)
	}
	for _, warning := range warnings {
		if _, printErr := fmt.Fprintln(cfg.Warnings, "Warning: "+warning); printErr != nil {
			return errors.Join(err, fmt.Errorf("writing a warning: %w", printErr))
		}
	}
	return err
}

// lock keeps out other runs of this step, through the API volume, and the writer of .env, through
// the install directory, until unlock is called. The writer locks only the latter, so the two
// cannot block each other for good.
//
// Without a lock on the API volume there is no run. An install directory that cannot be locked is a
// warning: this step still notices a file that changes while it works.
func lock(cfg Config) (unlock func(), warning string, err error) {
	if err := os.MkdirAll(cfg.APIDir, 0o711); err != nil { //nolint:gosec // the reader is another user
		return nil, "", fmt.Errorf("creating %s: %w", cfg.APIDir, err)
	}
	unlockVolume, err := lockDir(cfg.APIDir, cfg.lockWait)
	if err != nil {
		return nil, "", err
	}
	unlockInstall, err := lockDir(cfg.InstallDir, cfg.lockWait)
	if errors.Is(err, dirlock.ErrUnsupported) {
		return unlockVolume, fmt.Sprintf("%v; do not run zitadel-init at the same time as this step", err), nil
	}
	if err != nil {
		unlockVolume()
		return nil, "", err
	}
	return func() { unlockInstall(); unlockVolume() }, "", nil
}

// removeLeftovers removes the staging files of a run that was killed. The caller holds the lock, so
// none belongs to a run that is still at work.
func removeLeftovers(dirs ...string) error {
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("looking for staging files of an earlier run: %w", err)
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), stagingPrefix) {
				continue
			}
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return fmt.Errorf("removing a staging file of an earlier run: %w", err)
			}
		}
	}
	return nil
}

// export is one attempt of Run. It returns errChanged when it did not work on the files that are in
// the install directory now.
func export(cfg Config) (warnings []string, err error) {
	root, err := os.OpenRoot(cfg.InstallDir)
	if err != nil {
		return nil, fmt.Errorf("opening the install directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	dirOwner, err := ownerOf(root)
	if err != nil {
		return nil, err
	}

	inputs, err := openInputs(root)
	defer closeInputs(inputs)
	if err != nil {
		return nil, err
	}
	outputs, err := buildOutputs(cfg, inputs, dirOwner)
	if err != nil {
		return nil, err
	}
	if err := write(cfg, outputs, func() error { return checkAll(root, inputs) }); err != nil {
		return nil, err
	}

	for _, name := range inputNames {
		in, ok := inputs[name]
		if !ok {
			continue
		}
		// Before the change too: the mode is computed from the one that was checked, and a file
		// that has a second link by now is somebody else's as well.
		if err := in.check(root, name); err != nil {
			return warnings, err
		}
		changed, warning, err := tighten(in.file, in.info, dirOwner)
		if err != nil {
			return warnings, err
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
		if changed {
			in.mode &^= 0o077
			inputs[name] = in
			if err := in.check(root, name); err != nil {
				return warnings, err
			}
		}
	}
	return warnings, checkAll(root, inputs)
}

// checkAll looks at every name once more, also at those that led to no file.
func checkAll(root *os.Root, inputs map[string]input) error {
	for _, name := range inputNames {
		if in, ok := inputs[name]; ok {
			if err := in.check(root, name); err != nil {
				return err
			}
		} else if _, err := root.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s was not there before", errChanged, name)
		}
	}
	return nil
}

func ownerOf(root *os.Root) (uint32, error) {
	info, err := root.Stat(".")
	if err != nil {
		return 0, fmt.Errorf("reading the owner of the install directory: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("reading the owner of the install directory: no ownership information")
	}
	return st.Uid, nil
}

// openInputs opens every file of inputNames that exists. It returns those already open with an
// error too, for the caller to close.
func openInputs(root *os.Root) (map[string]input, error) {
	inputs := make(map[string]input, len(inputNames))
	for _, name := range inputNames {
		f, info, err := openPlain(root, name)
		if errors.Is(err, fs.ErrNotExist) && name != envFile {
			continue
		}
		if err != nil {
			return inputs, err
		}
		inputs[name] = input{file: f, info: info, mode: info.Mode().Perm()}
	}
	return inputs, nil
}

func closeInputs(inputs map[string]input) {
	for _, in := range inputs {
		_ = in.file.Close()
	}
}

// checkSource refuses a file to copy that belongs to neither the owner of the install directory nor
// root. This step reads as root, so it would otherwise hand on a file its operator cannot read.
func checkSource(name string, in input, dirOwner uint32) error {
	st, ok := in.info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("reading the owner of %s: no ownership information", name)
	}
	if st.Uid != dirOwner && st.Uid != 0 {
		return fmt.Errorf("%s belongs to user %d; this step copies it only when it belongs to user %d, the owner of the install directory, or to root", name, st.Uid, dirOwner)
	}
	return nil
}

func buildOutputs(cfg Config, inputs map[string]input, dirOwner uint32) ([]output, error) {
	for _, name := range []string{envFile, githubAppKeyFile} {
		if in, ok := inputs[name]; ok {
			if err := checkSource(name, in, dirOwner); err != nil {
				return nil, err
			}
		}
	}
	content := map[string][]byte{}
	for _, name := range []string{envFile, singleSignOnFile, githubAppKeyFile} {
		in, ok := inputs[name]
		if !ok {
			continue
		}
		b, err := io.ReadAll(in.file)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}
		content[name] = b
	}

	env := envfile.Generated(content[envFile])
	if err := checkValues(env, singleSignOn(content[envFile], content[singleSignOnFile])); err != nil {
		return nil, err
	}
	return []output{
		{dir: cfg.APIDir, name: "generated.env", owner: APIUser, content: renderEnv(env, GeneratedNames)},
		{dir: cfg.LauncherDir, name: "hosted.env", owner: 0, content: renderEnv(env, LauncherNames)},
		{dir: cfg.GitHubAppDir, name: githubAppKeyFile, owner: APIUser, content: content[githubAppKeyFile]},
	}, nil
}

// singleSignOn reports whether zitadel-init has an external identity provider to register. Compose
// gives it .env and then sso.env. A setting in this process's own environment wins over both, as
// it does in Compose.
func singleSignOn(env, sso []byte) bool {
	settings := envfile.Compose(env, sso)
	return slices.ContainsFunc(identityProviderNames, func(name string) bool {
		if value, ok := os.LookupEnv(name); ok {
			return value != ""
		}
		return settings[name] != ""
	})
}

// checkValues refuses an .env that lacks a value a service needs. It reads the file only: a value
// in this container's environment may be one from before the file changed.
func checkValues(env map[string]string, singleSignOn bool) error {
	for _, name := range GeneratedNames {
		if env[name] != "" {
			continue
		}
		if !slices.Contains(SingleSignOnNames, name) {
			return fmt.Errorf("%s is missing or empty in %s; run zitadel-init again, which writes it", name, envFile)
		}
		if singleSignOn {
			return fmt.Errorf("%s is missing or empty in %s, and an external identity provider is configured, which needs it; run zitadel-init again, which writes it", name, envFile)
		}
	}
	return nil
}

func renderEnv(env map[string]string, names []string) []byte {
	var b strings.Builder
	for _, name := range names {
		b.WriteString(name + "=" + env[name] + "\n")
	}
	return []byte(b.String())
}

// write replaces the outputs. Each is complete in a staging file beside it before the first rename,
// and recheck may still refuse at that point.
func write(cfg Config, outputs []output, recheck func() error) (err error) {
	defer func() {
		if err == nil {
			return
		}
		for _, out := range outputs {
			if out.staged != "" {
				_ = os.Remove(out.staged)
			}
		}
	}()
	for i := range outputs {
		if err := stage(cfg, &outputs[i]); err != nil {
			return fmt.Errorf("writing %s: %w", outputs[i].path(), err)
		}
	}
	if err := recheck(); err != nil {
		return err
	}
	for _, out := range outputs {
		if err := replace(cfg, out); err != nil {
			return fmt.Errorf("replacing %s: %w", out.path(), err)
		}
	}
	return nil
}

// stage creates the output's directory and its complete new version, under a name of this run's
// own.
func stage(cfg Config, out *output) error {
	if err := prepareDir(out.dir); err != nil {
		return err
	}
	if out.content == nil {
		return nil
	}
	f, err := os.CreateTemp(out.dir, stagingPrefix+out.name+"-*") // mode 0600
	if err != nil {
		return err
	}
	out.staged = f.Name()
	_, err = f.Write(out.content)
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = cfg.chown(f, out.owner, out.owner)
	}
	if err == nil {
		err = f.Chmod(0o400)
	}
	return errors.Join(err, f.Close())
}

// prepareDir makes dir enterable by a reader of any user and listable by its owner only. An engine
// creates a volume's directory itself, so an existing one gets the mode too.
func prepareDir(dir string) error {
	if err := os.MkdirAll(dir, 0o711); err != nil { //nolint:gosec // the readers are other users
		return err
	}
	d, err := os.Open(dir) //nolint:gosec // a volume of this step
	if err != nil {
		return err
	}
	return errors.Join(d.Chmod(0o711), d.Close())
}

func replace(cfg Config, out output) error {
	if out.content == nil {
		if err := os.Remove(out.path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if err := cfg.rename(out.staged, out.path()); err != nil {
		return err
	}
	d, err := os.Open(out.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close()) // makes the rename durable
}
