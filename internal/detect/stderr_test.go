package detect

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestStderrBecomesOneRecordPerLine(t *testing.T) {
	var got []string
	log := &strings.Builder{}
	l := &stderrLog{log: slog.New(slog.NewTextHandler(log, nil))}
	for _, p := range []string{"one\ntw", "o\n", strings.Repeat("x", 150), strings.Repeat("y", 150) + "\nend"} {
		if n, err := l.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("%d of %d bytes, %v", n, len(p), err)
		}
	}
	for line := range strings.Lines(log.String()) {
		_, text, _ := strings.Cut(strings.TrimSpace(line), " text=")
		got = append(got, text)
	}
	if want := []string{"one", "two", strings.Repeat("x", 150) + strings.Repeat("y", 50)}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%q", got)
	}
	l.flush() // the sidecar ended: its last line has no end
	if !strings.HasSuffix(log.String(), "text=end\n") {
		t.Fatalf("the last line is not logged:\n%s", log)
	}
	l.flush()
	if n := strings.Count(log.String(), "\n"); n != 4 {
		t.Fatalf("%d records, want 4: an empty line was logged", n)
	}
}

func TestMoreStderrIsSuppressedAndSaidSoOnce(t *testing.T) {
	log := &strings.Builder{}
	l := &stderrLog{log: slog.New(slog.NewTextHandler(log, nil))}
	records := func() int { return strings.Count(log.String(), "\n") }
	_, _ = l.Write([]byte(strings.Repeat("more\n", maxLines)))
	l.flush()
	if n := records(); n != maxLines || strings.Contains(log.String(), "suppressed") {
		t.Fatalf("%d records of as many lines as are logged:\n%s", n, log)
	}
	for range 100 {
		_, _ = l.Write([]byte("more\nmore"))
	}
	l.flush()
	if n := records(); n != maxLines+1 || strings.Count(log.String(), "suppressed") != 1 {
		t.Fatalf("%d records, want %d:\n%s", n, maxLines+1, log)
	}
}
