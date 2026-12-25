package detect

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// ADR-0025, decision 1, with the real Ring: which keyframes an episode gets
// for a start before, between and after the kept ones, that it stops at the
// first person, and that new ones follow.
func TestWhichKeyframesAnEpisodeGets(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 8 s: the ring runs on the real clock")
	}
	s := newStream(t)
	type ringCase struct {
		name, want string
		lab        lab
	}
	var cases []*ringCase
	add := func(name string, start time.Time, threshold float64, want string) {
		c := &ringCase{name: name, want: want}
		cases = append(cases, c)
		d, _ := c.lab.run(func(cfg *Config) { cfg.Threshold = threshold })
		t.Cleanup(d.Close)
		d.Begin(Episode{Camera: "gate", Start: start, Keyframes: s.ring})
	}

	// Confirmed before any keyframe: each new one, at most every 2.5 s.
	add("nothing kept", time.Now(), 0.99, "one, person 0.9 two, three, four")

	const apart = 2 * time.Second
	one := s.key(t, "one")
	time.Sleep(apart)
	two := s.key(t, "person 0.9 two")
	time.Sleep(apart)
	three := s.key(t, "three")
	time.Sleep(100 * time.Millisecond)

	add("before all, nobody found", one.Add(-time.Second), 0.95, "one, person 0.9 two, three, four")
	add("before all, a person in the second", one.Add(-time.Second), 0.45, "one, person 0.9 two, four")
	add("between the first two", one.Add(time.Second), 0.95, "one, person 0.9 two, three, four")
	add("between the last two", two.Add(time.Second), 0.95, "person 0.9 two, three, four")
	add("after all", three.Add(50*time.Millisecond), 0.95, "three, four")

	time.Sleep(3 * time.Second)
	s.key(t, "four")
	for _, c := range cases {
		want := strings.Split(c.want, ", ")
		until(t, 5*time.Second, func() bool { return len(c.lab.seen()) >= len(want) }, c.name+": "+c.want)
	}
	time.Sleep(200 * time.Millisecond)
	for _, c := range cases {
		if got := c.lab.seen(); !slices.Equal(got, strings.Split(c.want, ", ")) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
