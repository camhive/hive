//go:build unix

package update_test

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/camhive/hive/internal/update"
)

// The role decides the mode, whatever the umask of the machine that builds
// a package or of the service: a private umask would leave the packages'
// licences unreadable.
func TestPlaceGivesTheRolesModeWhateverTheUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	dir := t.TempDir()
	for role, want := range map[update.Role]os.FileMode{update.Executable: 0o755, update.Data: 0o644} {
		if _, err := update.Place(dir, update.BundleFile{Name: string(role), Role: role}, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(filepath.Join(dir, string(role))); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v, %v; want %v", role, st.Mode(), err, want)
		}
	}
}
