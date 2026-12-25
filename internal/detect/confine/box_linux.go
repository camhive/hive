package confine

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/camhive/hive/internal/detect"
	"github.com/camhive/hive/internal/update"
	"github.com/camhive/hive/internal/update/journal"
)

// Box is what a Hive that is root starts the sidecar of its own version in.
type Box struct {
	version string
	source  string              // the directory of the running hive's version
	files   []update.BundleFile // of the sidecar
	log     *slog.Logger
	said    string // why there is no control group, as last logged

	users  accounts
	copies copies
	group  group
	stored func() ([]string, error) // the versions the updater keeps
}

// New makes the box of the version that source holds: names are the
// sidecar's files, which the version's manifest must list. The error is
// os.ErrNotExist for a version without a manifest or without one of them.
func New(version, source string, names []string, log *slog.Logger) (*Box, error) {
	if version == "" {
		version = devVersion
	}
	all, err := update.Files(source)
	if err != nil {
		return nil, err
	}
	b := &Box{version: version, source: source, log: log, users: system, copies: systemCopies, group: systemGroup,
		stored: update.OpenVersions(journal.DefaultDir()).Stored}
	for _, name := range names {
		i := slices.IndexFunc(all, func(f update.BundleFile) bool { return f.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("confine: the manifest in %s does not list %s: %w", source, name, os.ErrNotExist)
		}
		b.files = append(b.files, all[i])
	}
	return b, nil
}

// CopyTo has the box keep its copies in dir instead of the Hive's own
// directory, for a program beside the Hive. dir is that program's alone, and
// it and all above it must be root's.
func (b *Box) CopyTo(dir string) { b.copies.dir = dir }

// Configure turns a detector's configuration for the files in the version's
// own directory into one for the box. It fails without the dedicated user
// (detect.ErrNoUser), and with one that is not for the sidecar alone
// (detect.ErrUserRefused).
func (b *Box) Configure(cfg detect.Config) (detect.Config, error) {
	user, err := b.users.lookup()
	if err != nil {
		return cfg, err
	}
	dir := b.copies.version(b.version)
	cfg.User = &user
	cfg.Binary, cfg.Model = filepath.Join(dir, filepath.Base(cfg.Binary)), filepath.Join(dir, filepath.Base(cfg.Model))
	cfg.Prepare = func() (string, error) { return b.prepare(user) }
	return cfg, nil
}

// prepare runs before every start of the sidecar: user must still be who it
// was, and the copies must be right. Without a control group it starts too:
// then the detector limits the memory in its own way.
func (b *Box) prepare(user detect.User) (cgroup string, err error) {
	if now, err := b.users.lookup(); err != nil || now != user {
		return "", errors.Join(fmt.Errorf("%w: it is not who it was when detection began", detect.ErrUserRefused), err)
	}
	if err := b.copies.place(b.version, b.source, b.files); err != nil {
		return "", err
	}
	keep, err := b.stored()
	if err == nil {
		err = b.copies.prune(append(keep, b.version))
	}
	if err != nil {
		b.log.Warn("copies of the object detector of old versions stay", "dir", b.copies.dir, "err", err)
	}
	cgroup, err = b.group.divide()
	if err != nil && err.Error() != b.said {
		b.said = err.Error()
		b.log.Warn("the object detector's memory has a bound and no cap: no control group for it", "err", err)
	}
	return cgroup, nil
}
