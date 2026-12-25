package confine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/camhive/hive/internal/detect"
)

const (
	users  = "root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534::/nonexistent:/usr/sbin/nologin\n+::::::\nowner:x:1000:1000:Owner:/home/owner:/bin/bash\n"
	groups = "root:x:0:\nvideo:x:44:owner\nowner:x:1000:\ncamhive-detect:x:991:\n"
	good   = "camhive-detect:x:990:991::/nonexistent:/usr/sbin/nologin\n"
	locked = "root:$y$j9T$hash:20000::::::\nowner:$y$j9T$hash:20000:0:99999:7:::\ncamhive-detect:!:20000::::::\n"
)

// writeAccounts makes the system's files in a new directory. An empty shadow
// is no file.
func writeAccounts(t *testing.T, passwd, group, shadow string) accounts {
	t.Helper()
	dir := t.TempDir()
	a := accounts{filepath.Join(dir, "passwd"), filepath.Join(dir, "group"), filepath.Join(dir, "shadow")}
	for path, content := range map[string]string{a.passwd: passwd, a.group: group, a.shadow: shadow} {
		if content == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func TestTheUserIsTakenOnlyWhenItHasNothing(t *testing.T) {
	for name, c := range map[string]struct {
		passwd, group string
		want          error
		says          string
	}{
		"as the package makes it": {users + good, groups, nil, ""},
		"with /bin/false":         {users + strings.Replace(good, "/usr/sbin/nologin", "/bin/false", 1), groups, nil, ""},
		"a member of its own":     {users + good, strings.Replace(groups, "x:991:", "x:991:camhive-detect", 1), nil, ""},
		"none":                    {users, groups, detect.ErrNoUser, "useradd"},
		"only a name like it":     {users + "x" + good, groups, detect.ErrNoUser, ""},
		"a shell":                 {users + strings.Replace(good, "/usr/sbin/nologin", "/bin/sh", 1), groups, detect.ErrUserRefused, "/bin/sh"},
		"the default shell":       {users + strings.Replace(good, "/usr/sbin/nologin", "", 1), groups, detect.ErrUserRefused, "shell"},
		"uid 0":                   {users + strings.Replace(good, "990", "0", 1), groups, detect.ErrUserRefused, "root"},
		"uid 0, written longer":   {users + strings.Replace(good, "990", "000", 1), groups, detect.ErrUserRefused, "root"},
		"gid 0":                   {users + strings.Replace(good, "991", "0", 1), groups, detect.ErrUserRefused, "root"},
		"uid -1":                  {users + strings.Replace(good, "990", "4294967295", 1), groups, detect.ErrUserRefused, "number"},
		"no uid":                  {users + strings.Replace(good, "990", "", 1), groups, detect.ErrUserRefused, "number"},
		"too large a gid":         {users + strings.Replace(good, "991", "4294967296", 1), groups, detect.ErrUserRefused, "number"},
		"somebody's uid":          {users + strings.Replace(good, "990", "1000", 1), groups, detect.ErrUserRefused, "owner"},
		"written twice":           {users + good + good, groups, detect.ErrUserRefused, "twice"},
		"half a line":             {users + "camhive-detect:x:990\n", groups, detect.ErrUserRefused, "line"},
		"another primary group":   {users + strings.Replace(good, "991", "44", 1), groups, detect.ErrUserRefused, "video"},
		"no such group":           {users + strings.Replace(good, "991", "992", 1), groups, detect.ErrUserRefused, "group"},
		"a group shared":          {users + good, groups + "disk:x:991:\n", detect.ErrUserRefused, "disk"},
		"another group's member":  {users + good, groups + "docker:x:500:owner,camhive-detect\n", detect.ErrUserRefused, "docker"},
		"its group is another's":  {users + good + "mallory:x:1001:991::/home/mallory:/bin/bash\n", groups, detect.ErrUserRefused, "mallory"},
		"its group has a member":  {users + good, strings.Replace(groups, "x:991:", "x:991:camhive-detect,owner", 1), detect.ErrUserRefused, "owner"},
		"a shell called nologin":  {users + strings.Replace(good, "/usr/sbin/nologin", "/home/owner/nologin", 1), groups, detect.ErrUserRefused, "/home/owner/nologin"},
		"a way out of /usr/sbin":  {users + strings.Replace(good, "/usr/sbin/nologin", "/usr/sbin/../../tmp/false", 1), groups, detect.ErrUserRefused, "/tmp/false"},
		"a shell without a path":  {users + strings.Replace(good, "/usr/sbin/nologin", "nologin", 1), groups, detect.ErrUserRefused, "nologin"},
		"no password needed":      {users + strings.Replace(good, ":x:", "::", 1), groups, detect.ErrUserRefused, "password"},
		"a password in passwd":    {users + strings.Replace(good, ":x:", ":$y$j9T$hash:", 1), groups, detect.ErrUserRefused, "password"},
		"locked in passwd":        {users + strings.Replace(good, ":x:", ":*:", 1), groups, nil, ""},
	} {
		u, err := writeAccounts(t, c.passwd, c.group, locked).lookup()
		if !errors.Is(err, c.want) || err != nil && !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %v that says %q", name, err, c.want, c.says)
		}
		if (err == nil) != (u == detect.User{UID: 990, GID: 991}) {
			t.Errorf("%s: %+v with %v", name, u, err)
		}
	}
	if _, err := (accounts{"/nowhere", "/nowhere", "/nowhere"}).lookup(); err == nil || errors.Is(err, detect.ErrNoUser) {
		t.Errorf("without /etc/passwd: %v", err)
	}
}

// Who knows a password of the user can become it, and then look into the
// sidecar's memory: at the pictures of the cameras.
func TestAUserWithAPasswordIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		shadow string
		ok     bool
	}{
		"as useradd leaves it":    {locked, true},
		"as rpm's leaves it":      {strings.Replace(locked, ":!:", ":!!:", 1), true},
		"with a star":             {strings.Replace(locked, ":!:", ":*:", 1), true},
		"locked again":            {strings.Replace(locked, ":!:", ":!$y$j9T$hash:", 1), true},
		"no entry":                {"root:*:20000::::::\n", true},
		"no such file":            {"", true},
		"a password":              {strings.Replace(locked, ":!:", ":$y$j9T$hash:", 1), false},
		"none needed":             {strings.Replace(locked, ":!:", "::", 1), false},
		"half a line":             {"camhive-detect\n", false},
		"a second entry with one": {locked + "camhive-detect:$y$j9T$hash:20000::::::\n", false},
	} {
		_, err := writeAccounts(t, users+good, groups, c.shadow).lookup()
		if c.ok && err != nil || !c.ok && (!errors.Is(err, detect.ErrUserRefused) || !strings.Contains(err.Error(), "password")) {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "hash") {
			t.Errorf("%s: the password is in the error: %v", name, err)
		}
	}
	// A list that is there and cannot be read, here a directory, may hold one.
	files := writeAccounts(t, users+good, groups, "")
	if err := os.Mkdir(files.shadow, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := files.lookup(); !errors.Is(err, detect.ErrUserRefused) || !strings.Contains(err.Error(), "password") {
		t.Errorf("unreadable: %v", err)
	}
}

func TestCreateUser(t *testing.T) {
	files := writeAccounts(t, users, groups, locked)
	write := func(p string) { _ = os.WriteFile(files.passwd, []byte(p), 0o600) }
	var ran []string
	useradd := func(name string, args ...string) error {
		ran = append(ran, name+" "+strings.Join(args, " "))
		write(users + good)
		return nil
	}
	for range 2 { // the second time it is there
		if err := files.create(useradd); err != nil {
			t.Fatal(err)
		}
	}
	if len(ran) != 1 {
		t.Fatalf("ran %q", ran)
	}
	// The packages make the same user.
	script, err := os.ReadFile("../../../deploy/packaging/postinstall.sh")
	if err != nil || !strings.Contains(string(script), ran[0]) {
		t.Errorf("postinstall.sh does not run %q (%v)", ran[0], err)
	}
	write(users + strings.Replace(good, "/usr/sbin/nologin", "/bin/sh", 1))
	if err := files.create(useradd); !errors.Is(err, detect.ErrUserRefused) || len(ran) != 1 {
		t.Errorf("one that is there and may too much: %v, ran %q", err, ran)
	}
	write(users)
	if err := files.create(func(string, ...string) error { return os.ErrPermission }); !errors.Is(err, os.ErrPermission) {
		t.Errorf("useradd fails: %v", err)
	}
}
