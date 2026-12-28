package video

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/camhive/hive/internal/testports"
)

// The cloud makes the credentials; whatever is in them stays a value in the engine's
// configuration, where another line could be a command to run.
var pushed = []ICEServer{
	{URL: "stun:stun.test:3478"},
	{URL: "turn:turn.test:3478?transport=udp", Username: "1700000000:hv_1", Password: "a+b/c="},
	{URL: "turns:turn.test:5349", Username: "12", Password: "0x1F"},
	{URL: "turn:turn.test:3478\nrunOnConnect: touch /tmp/x", Username: "u\"\\ # {[\u0085 \x7fü", Password: "p: |\n  - '\t\x01"},
}

// #290: what the cloud pushed belongs to the hive, not to one run of the engine: the
// first start has it, and so has every one after a hang, which ends in Stop, or a crash.
func TestTheEngineStartsWithTheServersLastPushed(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ports := testports.Get(t, 2)
	m, err := NewMediaMTX(MediaMTXConfig{Host: "127.0.0.1", APIPort: ports[0], WebRTCPort: ports[1], ArchiveDir: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = m.Stop() })
	has := func(when string, want []ICEServer) {
		t.Helper()
		eventually(t, when+" the servers", func() bool { // it says yes to a new list, and then takes it over with its API closed
			_, raw, err := m.api(t.Context(), http.MethodGet, "/v3/config/global/get", nil)
			if err != nil {
				return false
			}
			var got struct {
				Servers []iceEntry `json:"webrtcICEServers2"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			return slices.EqualFunc(got.Servers, want, func(a iceEntry, b ICEServer) bool { return ICEServer(a) == b })
		})
	}
	start := func() {
		t.Helper()
		if err := m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SetICEServers(t.Context(), pushed); err != nil {
		t.Fatalf("before the first start: %v", err)
	}
	start()
	has("at the first start", pushed)
	newer := pushed[1:2]
	if err := m.SetICEServers(t.Context(), newer); err != nil {
		t.Fatal(err)
	}
	has("running", newer)
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	start()
	has("after a stop", newer)
	p, err := os.FindProcess(m.PID())
	if err == nil {
		err = p.Kill()
	}
	if err != nil {
		t.Fatal(err)
	}
	<-m.Exited()
	_ = m.Stop()
	start()
	has("after a crash", newer)
}

func TestTheConfigurationKeepsTheServersAsValues(t *testing.T) {
	cfg := testCfg()
	cfg.ICEServers = pushed
	var got struct {
		Servers []struct{ URL, Username, Password string } `yaml:"webrtcICEServers2"`
		Run     string                                     `yaml:"runOnConnect"`
	}
	if err := yaml.Unmarshal([]byte(cfg.baseYAML(testPub)), &got); err != nil {
		t.Fatal(err)
	}
	if got.Run != "" || len(got.Servers) != len(pushed) {
		t.Fatalf("%+v", got)
	}
	for n, s := range got.Servers {
		if ICEServer(s) != pushed[n] {
			t.Errorf("%+v, want %+v", s, pushed[n])
		}
	}
}

// An engine that does not take the servers now, because it hangs, has them after its
// restart. A list that it would not start with is refused before anybody keeps it, and
// the refusal has no credentials in it.
func TestServersThatTheEngineDoesNotTakeNow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0") // the kernel takes the connection, nobody answers
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	m := asked(t, ln.Addr().String())
	m.proc = &process{}
	if err := m.SetICEServers(ctx, pushed); err == nil || !slices.Equal(m.ICEServers, pushed) {
		t.Errorf("it hangs: %v, kept %+v", err, m.ICEServers)
	}

	asks := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			return // every path answers
		}
		asks++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"no"}`)
	}))
	defer srv.Close()
	m = asked(t, srv.Listener.Addr().String())
	m.proc = &process{}
	m.ICEServers = pushed[:1]
	err = m.SetICEServers(t.Context(), []ICEServer{pushed[0], {URL: "http://user:s3cret@turn.test", Username: "u", Password: "s3cret"}})
	if err == nil || strings.Contains(err.Error(), "s3cret") || asks != 0 || !slices.Equal(m.ICEServers, pushed[:1]) {
		t.Errorf("a list to refuse: %v, asked %d times, kept %+v", err, asks, m.ICEServers)
	}
	if err := m.SetICEServers(t.Context(), pushed); err == nil || asks != 1 {
		t.Errorf("the engine refuses: %v, asked %d times", err, asks)
	}
}

// #294: for new servers MediaMTX closes its WebRTC server, that waits for its viewers, a
// viewer for its path, and a path for its disk: the API would stay closed, and the engine
// be given up with every recording. So the push waits for a path that does not answer: the
// cloud is told and repeats it before each remote viewer's offer.
//
// MediaMTX keeps each question for all paths while one of them waits: so there is one,
// whoever pushes. Its answer is of the time when it was asked, and another path may wait
// since then: the push asks anew.
func TestServersArePushedOnlyWhileEveryPathAnswers(t *testing.T) {
	const list, patch = "GET paths/list", "PATCH config/global/patch"
	disk := make(chan struct{})
	m, a := running(t, func(string) string { return "{}" })
	m.client.Timeout = 5 * time.Second
	a.wait = func(call string) {
		if call == list {
			<-disk
		}
	}
	for range 3 {
		began := time.Now()
		if err := m.SetICEServers(t.Context(), pushed); !errors.Is(err, errPathWaits) || !slices.Equal(m.ICEServers, pushed) {
			t.Errorf("a path waits: %v, kept %+v", err, m.ICEServers)
		}
		if waited := time.Since(began); waited > 3*time.Second { // the viewer's offer comes after it
			t.Errorf("a remote viewer waits %v", waited)
		}
	}
	if calls := a.asked(); !slices.Equal(calls, []string{list}) {
		t.Errorf("asked %v", calls)
	}
	time.AfterFunc(100*time.Millisecond, func() { close(disk) })
	if err := m.SetICEServers(t.Context(), pushed); err != nil {
		t.Errorf("the path answers: %v", err)
	}
	if calls := a.asked(); !slices.Equal(calls, []string{list, list, patch}) {
		t.Errorf("asked %v", calls)
	}
}
