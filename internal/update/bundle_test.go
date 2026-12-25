package update_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/camhive/hive/internal/update"
)

// entry is one member of a test archive; the zero kind is a regular file.
type entry struct {
	name, body string
	kind       byte  // a tar type flag
	size       int64 // declared instead of len(body), with no body behind it
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func tarOf(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.kind != 0 {
			h.Typeflag, h.Linkname, h.Size = e.kind, "/etc/passwd", 0
		}
		if e.size != 0 {
			h.Size = e.size
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.kind == 0 {
			_, _ = tw.Write([]byte(e.body))
		}
		if e.size != 0 { // nothing follows a header without its body
			_ = gz.Close()
			return buf.Bytes()
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func zipOf(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		h.SetMode(0o755)
		switch e.kind {
		case tar.TypeSymlink:
			h.SetMode(0o777 | fs.ModeSymlink)
		case tar.TypeDir:
			h.SetMode(0o755 | fs.ModeDir)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(e.body))
	}
	_ = zw.Close()
	return buf.Bytes()
}

const sidecar, model = "camhive-detect", "nanodet-plus-m_320.param"

// release is a bundle with a manifest, one more executable and one data
// file, under a top-level directory; tests spoil one thing of it.
type release struct {
	entries []entry
	files   []update.BundleFile
}

func newRelease() *release {
	r := &release{entries: []entry{{name: "hive_x/", kind: tar.TypeDir}, {name: "./notes", body: "not listed"}}}
	add := func(name string, role update.Role) {
		body := "body of " + name
		r.entries = append(r.entries, entry{name: "hive_x/" + name, body: body})
		r.files = append(r.files, update.BundleFile{Name: name, Role: role, SHA256: sum(body)})
	}
	for _, n := range update.BundleFiles {
		add(n, update.Executable)
	}
	add(sidecar, update.Executable)
	add(model, update.Data)
	r.entries = append(r.entries, entry{name: "hive_x/CHANGELOG", body: "not listed"},
		entry{name: "hive_x/" + strings.ToUpper(model), body: "not listed either: names are matched by case"})
	return r
}

// file is the manifest's line for name.
func (r *release) file(name string) *update.BundleFile {
	return &r.files[slices.IndexFunc(r.files, func(f update.BundleFile) bool { return f.Name == name })]
}

// drop takes name out of the archive and leaves it in the manifest.
func (r *release) drop(name string) {
	r.entries = slices.DeleteFunc(r.entries, func(e entry) bool { return e.name == "hive_x/"+name })
}

func (r *release) list(f update.BundleFile) { r.files = append(r.files, f) }
func (r *release) put(e entry)              { r.entries = append(r.entries, e) }

// all is the archive's content, the manifest last: a reader that wants it
// first has to look for it.
func (r *release) all(t *testing.T) []entry {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"files": r.files})
	if err != nil {
		t.Fatal(err)
	}
	return append(slices.Clone(r.entries), entry{name: "hive_x/bundle.json", body: string(raw)})
}

// install takes an archive the way an updater does: signed metadata,
// download, unpack, store. The version ends up stored or the error says why.
func install(t *testing.T, vs *update.Versions, archive []byte) error {
	t.Helper()
	repo := newRepo(t)
	repo.release(t, "linux_arm64", "0.1.5", archive, nil)
	offer, err := repo.source(t).Offer(context.Background(), "linux_arm64")
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "download")
	if err := offer.Download(context.Background(), nil, dst); err != nil {
		return err
	}
	return vs.Add(v(t, "0.1.5"), dst)
}

func stored(t *testing.T, dir string) []string {
	t.Helper()
	left, err := os.ReadDir(filepath.Join(dir, "versions", "0.1.5"))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(left))
	for _, e := range left {
		names = append(names, e.Name())
	}
	return names
}

// #204: the files the manifest lists are installed with their roles' modes,
// whatever archive they come in; a file it does not list is dropped.
func TestABundleWithAManifestInstallsWhatItLists(t *testing.T) {
	for name, pack := range map[string]func(*testing.T, []entry) []byte{"tar.gz": tarOf, "zip": zipOf} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			vs := update.OpenVersions(dir)
			r := newRelease()
			archive := pack(t, r.all(t))
			if err := install(t, vs, archive); err != nil {
				t.Fatal(err)
			}
			if err := update.CheckBundle(archive, update.Platform()); err != nil {
				t.Fatal(err)
			}
			want := append([]string{"MANIFEST.json", "bundle.json", sidecar, model}, update.BundleFiles...)
			slices.Sort(want)
			if got := stored(t, dir); !slices.Equal(got, want) {
				t.Fatalf("stored %v, want %v", got, want)
			}
			for _, f := range r.files {
				p := vs.File(v(t, "0.1.5"), f.Name)
				if got := read(t, p); got != "body of "+f.Name {
					t.Errorf("%s holds %q", f.Name, got)
				}
				st, _ := os.Stat(p)
				if exec := st.Mode().Perm()&0o111 != 0; runtime.GOOS != "windows" && exec != (f.Role == update.Executable) {
					t.Errorf("%s (%s) has mode %v", f.Name, f.Role, st.Mode().Perm())
				}
			}
			if err := vs.Verify(v(t, "0.1.5")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A bundle without a manifest (every release up to v0.1.12) installs its
// three files; whatever else it carries is dropped, doubles included.
func TestABundleWithoutAManifestInstallsTheThreeFiles(t *testing.T) {
	for name, pack := range map[string]func(*testing.T, []entry) []byte{"tar.gz": tarOf, "zip": zipOf} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			vs := update.OpenVersions(dir)
			r := newRelease()
			r.put(entry{name: "other/" + update.BundleFiles[0], body: "a second one"})
			r.put(entry{name: "hive_x/link", kind: tar.TypeSymlink, body: "/etc/passwd"})
			if err := install(t, vs, pack(t, r.entries)); err != nil {
				t.Fatal(err)
			}
			want := append([]string{"MANIFEST.json"}, update.BundleFiles...)
			slices.Sort(want)
			if got := stored(t, dir); !slices.Equal(got, want) {
				t.Fatalf("stored %v, want %v", got, want)
			}
			for _, n := range update.BundleFiles {
				p := vs.File(v(t, "0.1.5"), n)
				if st, _ := os.Stat(p); read(t, p) != "body of "+n || (runtime.GOOS != "windows" && st.Mode().Perm()&0o100 == 0) {
					t.Errorf("%s: %q, %v", n, read(t, p), st.Mode())
				}
			}
		})
	}
}

// Everything the updater refuses in a bundle that has a manifest. The
// updater runs as root and the hive executes what it stores, so a name is
// untrusted input even inside a signed archive.
func TestABundleItsManifestDoesNotCoverIsRefused(t *testing.T) {
	hive := update.BundleFiles[0]
	extra := func(name string) func(*release) {
		return func(r *release) {
			r.list(update.BundleFile{Name: name, Role: update.Data, SHA256: sum("x")})
			r.put(entry{name: "hive_x/" + name, body: "x"})
		}
	}
	for name, spoil := range map[string]func(*release){
		"a listed file is missing":             func(r *release) { r.drop(model) },
		"a listed file has another checksum":   func(r *release) { r.file(sidecar).SHA256 = sum("something else") },
		"a known file has another checksum":    func(r *release) { r.file(hive).SHA256 = sum("something else") },
		"a known file is not listed":           func(r *release) { r.files = r.files[1:] },
		"a known file is listed as data":       func(r *release) { r.file(hive).Role = update.Data },
		"a role nobody knows":                  func(r *release) { r.file(model).Role = "library" },
		"a file without a role":                func(r *release) { r.file(model).Role = "" },
		"a file without a checksum":            func(r *release) { r.file(model).SHA256 = "" },
		"a checksum that is none":              func(r *release) { r.file(model).SHA256 = strings.Repeat("z", 64) },
		"a name with a directory":              extra("sub/file"),
		"a name with a Windows separator":      extra(`sub\file`),
		"a parent directory":                   extra(".."),
		"a name that climbs out":               extra("../file"),
		"the directory itself":                 extra("."),
		"an absolute name":                     extra("/etc/cron.d/file"),
		"a drive":                              extra("C:file"),
		"an alternate data stream":             extra("model:stream"),
		"a hidden name":                        extra(".profile"),
		"a trailing dot (Windows drops it)":    extra("model."),
		"a control character":                  extra("model\n"),
		"a Windows device":                     extra("CON"),
		"a Windows device, any case, any end":  extra("nul.txt"),
		"a Windows device with two ends":       extra("Aux.param.bin"),
		"a Windows port":                       extra("COM1.dll"),
		"another Windows port":                 extra("LPT0"),
		"an empty name":                        func(r *release) { r.file(model).Name = "" },
		"a very long name":                     extra(strings.Repeat("a", 200)),
		"the manifest lists itself":            extra("bundle.json"),
		"the store's own manifest":             extra("MANIFEST.json"),
		"the store's own manifest, other case": extra("manifest.JSON"),
		"a known name in another case":         extra(strings.ToUpper(hive)),
		"a name listed twice":                  func(r *release) { r.list(*r.file(model)) },
		"a name listed twice, other case": func(r *release) {
			r.list(update.BundleFile{Name: strings.ToUpper(model), Role: update.Data, SHA256: sum("x")})
		},
		"too many files":                       func(r *release) { manyFiles(r, 200) },
		"a listed name twice in the archive":   func(r *release) { r.put(entry{name: "other/" + model, body: "body of " + model}) },
		"two manifests":                        func(r *release) { r.put(entry{name: "bundle.json", body: "{}"}) },
		"a symlink under a listed name":        func(r *release) { r.drop(model); r.put(entry{name: "hive_x/" + model, kind: tar.TypeSymlink}) },
		"a symlink nobody lists":               func(r *release) { r.put(entry{name: "hive_x/lib", kind: tar.TypeSymlink}) },
		"a member that climbs out":             func(r *release) { r.drop(model); r.put(entry{name: "../../" + model, body: "body of " + model}) },
		"a member with an absolute path":       func(r *release) { r.drop(model); r.put(entry{name: "/etc/" + model, body: "body of " + model}) },
		"an unlisted member that climbs out":   func(r *release) { r.put(entry{name: "../../x", body: "x"}) },
		"one that climbs out of Windows":       func(r *release) { r.put(entry{name: `..\..\x`, body: "x"}) },
		"a listed name twice, once by Windows": func(r *release) { r.put(entry{name: `sub\` + model, body: "body of " + model}) },
	} {
		for kind, pack := range map[string]func(*testing.T, []entry) []byte{"tar.gz": tarOf, "zip": zipOf} {
			t.Run(name+" "+kind, func(t *testing.T) {
				r := newRelease()
				spoil(r)
				refused(t, pack(t, r.all(t)))
			})
		}
	}
}

// Releases are signed on Linux for every hive: what a Windows hive would
// refuse is refused there too, and a name that only looks like a device's
// is not. A member that differs from a listed one by case is another file,
// which nobody lists.
func TestTheReleaseCheckIsTheSameOnEverySystem(t *testing.T) {
	bundle := func(more ...entry) ([]entry, []update.BundleFile) {
		var all []entry
		files := make([]update.BundleFile, 0, 3+len(more))
		for _, n := range update.KnownFiles("windows") {
			all = append(all, entry{name: n, body: "body of " + n})
			files = append(files, update.BundleFile{Name: n, Role: update.Executable, SHA256: sum("body of " + n)})
		}
		for _, e := range more {
			files = append(files, update.BundleFile{Name: e.name, Role: update.Data, SHA256: sum(e.body)})
		}
		return append(all, more...), files
	}
	zipped := func(all []entry, files []update.BundleFile) []byte {
		raw, err := json.Marshal(map[string]any{"files": files})
		if err != nil {
			t.Fatal(err)
		}
		return zipOf(t, append(all, entry{name: update.ManifestName, body: string(raw)}))
	}
	for _, n := range []string{"CON", "prn", "nul.txt", "aux.param", "COM1.dll", "com0", "LPT9", "lpt1.tar.gz"} {
		all, files := bundle(entry{name: n, body: "x"})
		if _, err := update.NewManifest("windows", files); !errors.Is(err, update.ErrBundle) {
			t.Errorf("NewManifest lists %s: %v", n, err)
		}
		if err := update.CheckBundle(zipped(all, files), "windows_amd64"); !errors.Is(err, update.ErrBundle) {
			t.Errorf("CheckBundle takes %s: %v", n, err)
		}
	}
	for _, n := range []string{`sub\hive.exe`, `..\..\x`, `\x`} {
		all, files := bundle()
		if err := update.CheckBundle(zipped(append(all, entry{name: n, body: "x"}), files), "windows_amd64"); !errors.Is(err, update.ErrBundle) {
			t.Errorf("CheckBundle takes the member %s: %v", n, err)
		}
	}
	all, files := bundle(entry{name: "console.txt", body: "x"}, entry{name: "com10", body: "x"}, entry{name: "model.con", body: "x"})
	if _, err := update.NewManifest("windows", files); err != nil {
		t.Error(err)
	}
	if err := update.CheckBundle(zipped(append([]entry{{name: "HIVE.EXE", body: "another"}}, all...), files), "windows_amd64"); err != nil {
		t.Error(err)
	}
}

// The manifest itself, and what only a tar can hold.
func TestAnArchiveWithTricksIsRefused(t *testing.T) {
	last := func(all []entry) *entry { return &all[len(all)-1] } // the manifest
	resize := func(all []entry, size int64) []entry {
		all = slices.DeleteFunc(all, func(e entry) bool { return e.name == "hive_x/"+model })
		return append(all, entry{name: "hive_x/" + model, size: size})
	}
	for name, spoil := range map[string]func([]entry) []entry{
		"a manifest that is a link":          func(all []entry) []entry { last(all).kind = tar.TypeSymlink; return all },
		"a manifest that is a directory":     func(all []entry) []entry { last(all).kind = tar.TypeDir; return all },
		"a manifest that is not JSON":        func(all []entry) []entry { last(all).body = "hive mediamtx"; return all },
		"a manifest with something after it": func(all []entry) []entry { last(all).body += "{}"; return all },
		"a manifest that is far too long":    func(all []entry) []entry { last(all).body += strings.Repeat(" ", 1<<16); return all },
		"a manifest that lists nothing":      func(all []entry) []entry { last(all).body = "{}"; return all },
		"a hard link under a listed name": func(all []entry) []entry {
			i := slices.IndexFunc(all, func(e entry) bool { return e.name == "hive_x/"+model })
			all[i].kind = tar.TypeLink
			return all
		},
		"a device nobody lists":         func(all []entry) []entry { return append(all, entry{name: "hive_x/dev", kind: tar.TypeChar}) },
		"larger than any bundle":        func(all []entry) []entry { return resize(all, 2<<30) },
		"larger than any bundle in sum": func(all []entry) []entry { return resize(all, update.MaxBundle-1) },
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, tarOf(t, spoil(newRelease().all(t))))
		})
	}
}

// refused installs an archive that must not end up stored, and wants the
// updater's own verdict: not an archive that happened to end early.
func refused(t *testing.T, archive []byte) {
	t.Helper()
	dir := t.TempDir()
	vs := update.OpenVersions(dir)
	err := install(t, vs, archive)
	if err == nil {
		t.Fatalf("installed: %v", stored(t, dir))
	}
	if !errors.Is(err, update.ErrBundle) {
		t.Fatalf("refused, but not for what is wrong: %v", err)
	}
	if vs.Has(v(t, "0.1.5")) {
		t.Fatalf("refused (%v) and yet stored", err)
	}
	// Whoever signs the release hears it first.
	if err := update.CheckBundle(archive, update.Platform()); !errors.Is(err, update.ErrBundle) {
		t.Fatalf("CheckBundle: %v", err)
	}
}

func manyFiles(r *release, n int) {
	for i := range n {
		name := "file" + strings.Repeat("x", i%50) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		r.list(update.BundleFile{Name: name, Role: update.Data, SHA256: sum("x")})
		r.put(entry{name: "hive_x/" + name, body: "x"})
	}
}

// A zip that declares more than any bundle holds is refused before a byte
// of the file is unpacked.
func TestAZipLargerThanAnyBundleIsRefused(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateRaw(&zip.FileHeader{Name: update.BundleFiles[0], Method: zip.Deflate, UncompressedSize64: 1 << 63, CompressedSize64: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("x"))
	_ = zw.Close()
	refused(t, buf.Bytes())
}

// In a bundle without a manifest a link under a known name is passed over,
// as tar archives always had it.
func TestALinkIsNeverAKnownFile(t *testing.T) {
	hive := update.BundleFiles[0]
	for name, archive := range map[string][]byte{
		"symlink tar.gz":   tarOf(t, append([]entry{{name: "a/" + hive, kind: tar.TypeSymlink}}, newRelease().entries...)),
		"hard link tar.gz": tarOf(t, append([]entry{{name: "a/" + hive, kind: tar.TypeLink}}, newRelease().entries...)),
		"symlink zip":      zipOf(t, append([]entry{{name: "a/" + hive, kind: tar.TypeSymlink, body: "/etc/passwd"}}, newRelease().entries...)),
	} {
		vs := update.OpenVersions(t.TempDir())
		if err := install(t, vs, archive); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := read(t, vs.File(v(t, "0.1.5"), hive)); got != "body of "+hive {
			t.Errorf("%s: the hive is %q", name, got)
		}
	}
}

// The release tooling cannot write a manifest an updater refuses.
func TestNewManifestRefusesWhatAnUpdaterWould(t *testing.T) {
	files := newRelease().files
	if _, err := update.NewManifest(runtime.GOOS, files); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]update.BundleFile{
		"itself":           {Name: update.ManifestName, Role: update.Data, SHA256: sum("x")},
		"a path":           {Name: "a/b", Role: update.Data, SHA256: sum("x")},
		"no such checksum": {Name: "a", Role: update.Data, SHA256: strings.Repeat("z", 64)},
	} {
		if _, err := update.NewManifest(runtime.GOOS, append(slices.Clone(files), f)); !errors.Is(err, update.ErrBundle) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := update.NewManifest(runtime.GOOS, nil); !errors.Is(err, update.ErrBundle) {
		t.Errorf("nothing listed: %v", err)
	}
}

// Place makes new files only: it neither replaces one nor follows a link
// somebody left at its place.
func TestPlaceWritesNewFilesOnly(t *testing.T) {
	dir, victim := t.TempDir(), filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, model)); err != nil {
		t.Skip(err)
	}
	if _, err := update.Place(dir, update.BundleFile{Name: model, Role: update.Data}, strings.NewReader("x")); err == nil || read(t, victim) != "mine" {
		t.Fatalf("wrote through a link: %v, %q", err, read(t, victim))
	}
}

// A bundle without a manifest has no checksum that would show a file cut off.
func TestPlaceReportsACopyThatBreaksOff(t *testing.T) {
	broken := io.MultiReader(strings.NewReader("half"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if _, err := update.Place(t.TempDir(), update.BundleFile{Name: model, Role: update.Data}, broken); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckBundleLeavesNothingBehind(t *testing.T) {
	tmp := t.TempDir()
	for _, n := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(n, tmp)
	}
	if err := update.CheckBundle(tarOf(t, newRelease().all(t)), update.Platform()); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// Fields a later release may add do not stop this updater, which stays on
// a hive until its next package.
func TestAManifestWithFieldsOfALaterReleaseInstalls(t *testing.T) {
	r := newRelease()
	all := r.all(t)
	m := &all[len(all)-1]
	m.body = strings.Replace(m.body, `{"files":[{`, `{"note":"later","files":[{"size":1,`, 1)
	if err := install(t, update.OpenVersions(t.TempDir()), tarOf(t, all)); err != nil {
		t.Fatal(err)
	}
}

// bundleSource offers a bundle and fetches an archive as a Source does.
type bundleSource struct {
	t       *testing.T
	archive []byte
	fetched chan error
}

func (b *bundleSource) Check(context.Context) (update.Target, error) {
	return update.Target{Version: v(b.t, "0.1.5"), Rollout: 100}, nil
}

func (b *bundleSource) Fetch(ctx context.Context, dst string) error {
	repo := newRepo(b.t)
	repo.release(b.t, "linux_arm64", "0.1.5", b.archive, nil)
	offer, err := repo.source(b.t).Offer(ctx, "linux_arm64")
	if err == nil {
		err = offer.Download(ctx, nil, dst)
	}
	b.fetched <- err
	return err
}

// #204 done-when: a missing or altered file fails the install, and the
// version that runs is not even stopped.
func TestARefusedBundleLeavesTheRunningVersionAlone(t *testing.T) {
	for name, spoil := range map[string]func(*release){
		"missing": func(r *release) { r.drop(sidecar) },
		"altered": func(r *release) { r.file(model).SHA256 = sum("as signed for") },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRelease()
			spoil(r)
			hives := &fakeHives{}
			src := &bundleSource{t: t, archive: tarOf(t, r.all(t)), fetched: make(chan error, 8)}
			s, vs, events := supervisorWith(t, hives, src, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go s.Run(ctx)
			if err := <-src.fetched; !errors.Is(err, update.ErrBundle) {
				t.Fatalf("fetched: %v", err)
			}
			s.CheckNow(ctx) // returns once the first check is over
			if cur, _ := vs.Current(); cur.String() != "0.1.4" || vs.Has(v(t, "0.1.5")) || hives.runningVersion() != "0.1.4" {
				t.Fatalf("current %v, running %q", cur, hives.runningVersion())
			}
			hives.mu.Lock()
			defer hives.mu.Unlock()
			if hives.stopped != 0 || len(hives.started) != 1 || len(events()) != 0 {
				t.Fatalf("stopped %d times, started %v, events %v", hives.stopped, hives.started, events())
			}
		})
	}
}

// packageDir is a package's directory: the files of a release and its
// manifest side by side.
func packageDir(t *testing.T, r *release) string {
	t.Helper()
	d := t.TempDir()
	for _, e := range r.all(t) {
		if e.kind != 0 {
			continue
		}
		if err := os.WriteFile(filepath.Join(d, filepath.Base(e.name)), []byte(e.body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// ADR-0025 decision 2: a hive gets the sidecar with a package too, so the
// bundle next to the updater is read by its manifest like a downloaded one.
func TestAPackagedBundleIsSeededByItsManifest(t *testing.T) {
	dir := t.TempDir()
	vs := update.OpenVersions(dir)
	r := newRelease()
	pkg := packageDir(t, r)
	if err := vs.Seed(v(t, "0.1.5"), pkg); err != nil {
		t.Fatal(err)
	}
	want := append([]string{"MANIFEST.json", "bundle.json", sidecar, model}, update.BundleFiles...)
	slices.Sort(want)
	if got := stored(t, dir); !slices.Equal(got, want) {
		t.Fatalf("stored %v, want %v", got, want)
	}

	// A package file that is not what its manifest says: the version
	// stored before stays as it was.
	if err := os.WriteFile(filepath.Join(pkg, sidecar), []byte("half written"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := vs.Seed(v(t, "0.1.5"), pkg); !errors.Is(err, update.ErrBundle) {
		t.Fatalf("seeded a changed package: %v", err)
	}
	if err := vs.Verify(v(t, "0.1.5")); err != nil || read(t, vs.File(v(t, "0.1.5"), sidecar)) != "body of "+sidecar {
		t.Fatalf("the stored version changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "versions", "0.1.5.partial")); err == nil {
		t.Fatal("the failed copy was left behind")
	}
}

// What the updater checks before every start covers every listed file.
func TestAStoredFileOfAnyRoleIsCheckedBeforeAStart(t *testing.T) {
	for _, name := range []string{sidecar, model, "bundle.json"} {
		vs := update.OpenVersions(t.TempDir())
		if err := vs.Seed(v(t, "0.1.5"), packageDir(t, newRelease())); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vs.File(v(t, "0.1.5"), name), []byte("changed"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := vs.Verify(v(t, "0.1.5")); !errors.Is(err, update.ErrChanged) {
			t.Errorf("%s changed: %v", name, err)
		}
	}
	// A record that vouches for nothing is no reason to start the hive.
	vs := update.OpenVersions(t.TempDir())
	if err := vs.Seed(v(t, "0.1.5"), packageDir(t, newRelease())); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vs.File(v(t, "0.1.5"), "MANIFEST.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := vs.Verify(v(t, "0.1.5")); !errors.Is(err, update.ErrChanged) {
		t.Errorf("an empty record: %v", err)
	}
}

// For the detector client (#156): what the directory a hive runs from holds.
func TestFilesListsAnInstalledVersion(t *testing.T) {
	vs := update.OpenVersions(t.TempDir())
	dir := func(ver string) string { return filepath.Dir(vs.File(v(t, ver), "hive")) }
	r := newRelease()
	if err := vs.Seed(v(t, "0.1.5"), packageDir(t, r)); err != nil {
		t.Fatal(err)
	}
	got, err := update.Files(dir("0.1.5"))
	if err != nil || !slices.Equal(got, r.files) {
		t.Fatalf("files = %+v, %v; want %+v", got, err, r.files)
	}
	// Installed by an updater that knows no manifest, or not at all.
	if err := vs.Add(v(t, "0.1.4"), bundleDir(t, "old")); err != nil {
		t.Fatal(err)
	}
	for _, ver := range []string{"0.1.4", "0.1.3"} {
		if got, err := update.Files(dir(ver)); got != nil || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %+v, %v", ver, got, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir("0.1.5"), "bundle.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := update.Files(dir("0.1.5")); got != nil || !errors.Is(err, update.ErrBundle) {
		t.Errorf("a manifest that lists nothing: %+v, %v", got, err)
	}
}
