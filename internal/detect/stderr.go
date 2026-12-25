package detect

import (
	"bytes"
	"log/slog"
)

// maxLines is how many lines of one sidecar's stderr are logged, and one more
// says that there was more. A healthy one writes one or two; a subverted one
// must not fill the log.
const maxLines = 20

// stderrLog logs what the sidecar writes to stderr, line by line, each cut
// to maxText.
type stderrLog struct {
	log   *slog.Logger
	line  []byte
	lines int
	full  bool // it wrote more than is logged
}

func (l *stderrLog) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && l.lines < maxLines {
		text, rest, ends := bytes.Cut(p, []byte("\n"))
		l.line = append(l.line, text[:min(len(text), maxText-len(l.line))]...)
		if ends {
			l.record()
		}
		p = rest
	}
	if len(p) > 0 && !l.full {
		l.full = true
		l.log.Warn("camhive-detect writes more to stderr: the rest is suppressed")
	}
	return n, nil
}

// flush logs a last line that was not ended: the reason of a start that
// failed may be one. Call it when the sidecar is gone.
func (l *stderrLog) flush() {
	if len(l.line) > 0 {
		l.record()
	}
}

func (l *stderrLog) record() {
	l.log.Warn("camhive-detect says", "text", string(l.line))
	l.line = l.line[:0]
	l.lines++
}
