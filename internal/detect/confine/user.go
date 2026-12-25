// Package confine gives a Hive that runs as root the box that ADR-0025,
// decision 7 describes for the object detector's sidecar on Linux: the
// dedicated user camhive-detect, copies of the files whose checksums it has
// verified, and a control group with a cap on the memory. A Hive that is not
// root needs none of it.
//
// It trusts what only root can change: the manifest of its own version,
// the system's lists of users and groups, directories that root alone can write in.
// Whatever fails here ends in no detection, never in a Hive without
// recording.
package confine

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/camhive/hive/internal/detect"
)

// Account is the name of the dedicated user and of its group.
const Account = "camhive-detect"

// systemDirs are where the system has its programs: root's alone.
var systemDirs = []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"}

// devVersion stands for the version of a hive that was not released.
const devVersion = "dev"

// userAdd makes the user: no login, no home, no group but its own.
// deploy/packaging/postinstall.sh has the same line.
var userAdd = []string{"useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin", Account}

// accounts are the system's files of users and groups. They are read as they
// are: the Hive is built without cgo, and a user that only a directory
// service knows is not one that the package or `hive install` made.
// deploy/packaging/postinstall.sh looks in the same /etc/passwd.
type accounts struct{ passwd, group, shadow string }

var system = accounts{"/etc/passwd", "/etc/group", "/etc/shadow"}

// create makes the dedicated user with run, which runs a program, unless there
// is one; that must be as the package's.
func (a accounts) create(run func(string, ...string) error) error {
	_, err := a.lookup()
	if !errors.Is(err, detect.ErrNoUser) {
		return err
	}
	if err := run(userAdd[0], userAdd[1:]...); err != nil {
		return err
	}
	_, err = a.lookup()
	return err
}

// lookup finds the dedicated user: detect.ErrNoUser when there is none, and
// detect.ErrUserRefused when it can do or be more than the package's.
func (a accounts) lookup() (detect.User, error) {
	users, err := records(a.passwd)
	if err != nil {
		return detect.User{}, err
	}
	groups, err := records(a.group)
	if err != nil {
		return detect.User{}, err
	}
	var own []string
	for _, u := range users {
		if u[0] != Account {
			continue
		}
		if own != nil {
			return refused("it is in %s twice", a.passwd)
		}
		own = u
	}
	if own == nil {
		return detect.User{}, fmt.Errorf("%w in %s: a package or `hive install` makes it, or root with `%s`", detect.ErrNoUser, a.passwd, strings.Join(userAdd, " "))
	}
	user, err := judge(own, users, groups)
	if err == nil {
		err = a.locked(own[1])
	}
	if err != nil {
		return detect.User{}, err
	}
	return user, nil
}

// locked checks that nobody can become the user with a password: whoever has
// its uid can look into the sidecar's memory, at the pictures of the cameras.
// field is the password's in /etc/passwd, where x means /etc/shadow. No such
// file, or no entry in it, is no password; one that cannot be read may have
// one.
func (a accounts) locked(field string) error {
	if field != "x" && !isLocked(field) {
		return noPassword("%s has one, or it needs none", a.passwd)
	}
	entries, err := records(a.shadow)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return noPassword("whether it has one is not known: %v", err)
	}
	for _, e := range entries {
		if e[0] == Account && (len(e) < 2 || !isLocked(e[1])) {
			return noPassword("%s has one, or it needs none", a.shadow)
		}
	}
	return nil
}

// isLocked reports whether no password fits a field, as useradd leaves it. An
// empty one fits without a password.
func isLocked(field string) bool {
	return strings.HasPrefix(field, "!") || strings.HasPrefix(field, "*")
}

func noPassword(format string, args ...any) error {
	_, err := refused("it must have no password: "+format, args...)
	return err
}

// records are the lines of a file like /etc/passwd, in fields.
func records(file string) ([][]string, error) {
	raw, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil, err
	}
	var out [][]string
	for line := range strings.Lines(string(raw)) {
		out = append(out, strings.Split(strings.TrimRight(line, "\r\n"), ":"))
	}
	return out, nil
}

func refused(format string, args ...any) (detect.User, error) {
	return detect.User{}, fmt.Errorf("%w: %s", detect.ErrUserRefused, fmt.Sprintf(format, args...))
}

// judge checks that the user of the line own has no way in, no rights of root
// and nothing in common with anybody else.
func judge(own []string, users, groups [][]string) (detect.User, error) {
	if len(own) != 7 {
		return refused("its line in the list of users has %d fields, not 7", len(own))
	}
	uid, err := unprivileged(own[2])
	if err != nil {
		return detect.User{}, err
	}
	gid, err := unprivileged(own[3])
	if err != nil {
		return detect.User{}, err
	}
	if !noLogin(own[6]) {
		return refused("it has the shell %q, not the system's nologin", own[6])
	}
	if err := errors.Join(judgeUsers(uid, gid, users), judgeGroups(gid, groups)); err != nil {
		return detect.User{}, err
	}
	return detect.User{UID: uid, GID: gid}, nil
}

// noLogin reports whether shell is the system's program that lets nobody in.
func noLogin(shell string) bool {
	dir, name := path.Split(shell)
	return (name == "nologin" || name == "false") && slices.Contains(systemDirs, path.Clean(dir))
}

// judgeUsers checks that no other user has the uid or the primary group.
func judgeUsers(uid, gid uint32, users [][]string) error {
	for _, u := range users {
		if u[0] == Account || len(u) < 4 {
			continue
		}
		if same(u[2], uid) || same(u[3], gid) {
			_, err := refused("%s has its uid %d or its group %d too", u[0], uid, gid)
			return err
		}
	}
	return nil
}

// judgeGroups checks that the user's only group is its own, and nobody else's.
func judgeGroups(gid uint32, groups [][]string) error {
	has := false
	for _, g := range groups {
		if len(g) < 4 {
			continue
		}
		primary, members := same(g[2], gid), strings.Split(g[3], ",")
		if err := judgeGroup(g[0], primary, members); err != nil {
			return err
		}
		has = has || primary
	}
	if !has {
		_, err := refused("its group %d is not %s", gid, Account)
		return err
	}
	return nil
}

// judgeGroup checks one group; primary: it has the gid of the user's own.
func judgeGroup(name string, primary bool, members []string) error {
	var err error
	other := func(m string) bool { return m != "" && m != Account }
	switch {
	case name == Account && slices.ContainsFunc(members, other):
		_, err = refused("its group has the members %s", strings.Join(members, ","))
	case name != Account && (primary || slices.Contains(members, Account)):
		_, err = refused("it is in the group %s", name)
	}
	return err
}

// unprivileged reads the user's uid or gid, which must not be root's.
func unprivileged(s string) (uint32, error) {
	n, ok := number(s)
	var err error
	switch {
	case !ok:
		_, err = refused("%q is not a number an account can have", s)
	case n == 0:
		_, err = refused("it is root or in root's group")
	}
	return n, err
}

// number reads a uid or a gid. The largest is not one: to the kernel it means
// "leave it as it is".
func number(s string) (uint32, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	return uint32(n), err == nil && n != math.MaxUint32
}

func same(s string, id uint32) bool {
	n, ok := number(s)
	return ok && n == id
}
