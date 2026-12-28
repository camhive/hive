package update

import "path/filepath"

// Intercept puts by in the way of every write of a file of the store.
func (s *Versions) Intercept(by func(file string, write func() error) error) {
	s.write = func(path string, data []byte) error {
		return by(filepath.Base(path), func() error { return writeAtomic(path, data) })
	}
}
