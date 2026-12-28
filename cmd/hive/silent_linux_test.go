package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/version"
	"github.com/camhive/hive/internal/video/enginetest"
)

const turnPassword = "relay-s3cret"

// pushTURN is what the cloud pushed to an earlier run of the hive.
func pushTURN(t *testing.T, st *store.Store) {
	t.Helper()
	doc := `{"servers":[{"urls":["turn:turn.test:3478"],"username":"1700000000:hv_1","credential":"` + turnPassword + `"}]}`
	if err := st.CloudState().Put(t.Context(), hiveagent.StateICE, []byte(doc)); err != nil {
		t.Fatal(err)
	}
}

// engineHasTURN reads the configuration that the engine was started with.
func (f *foreground) engineHasTURN() bool {
	raw, _ := os.ReadFile(filepath.Join(f.engineDir(), "mediamtx.yml"))
	return bytes.Contains(raw, []byte("turn:turn.test:3478")) && bytes.Contains(raw, []byte(turnPassword))
}

// #290: the cloud pushes the TURN servers every few days, so every engine that the hive
// starts has them: the first one of a hive that was started again, and the one after a
// crash. They are nobody's to read in the log.
func TestEveryEngineHasTheTURNServersOfTheCloud(t *testing.T) {
	withStandIn(t, "")
	paths, api := dataDir(t)
	st, err := openStore(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	pushTURN(t, st)
	_ = st.Close()
	f := &foreground{t: t, paths: paths, api: api}
	f.start()
	f.until("the engine and the API", func() bool { return enginetest.PID(f.engineDir()) != 0 && f.answers() })
	if !f.engineHasTURN() {
		t.Error("the first engine has no TURN server")
	}
	engine := f.engine()
	if err := os.Remove(filepath.Join(f.engineDir(), "mediamtx.yml")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(engine, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	f.until("another engine", func() bool { now := enginetest.PID(f.engineDir()); return now != 0 && now != engine })
	if !f.engineHasTURN() {
		t.Error("the engine after a crash has no TURN server")
	}
	_ = f.cmd.Process.Signal(syscall.SIGTERM)
	f.stopped()
	if strings.Contains(f.log.String(), turnPassword) {
		t.Error("the password is in the log")
	}
}

// engine is the process id of this hive's engine, after a look at its parent.
func (f *foreground) engine() int {
	f.t.Helper()
	pid := enginetest.PID(f.engineDir())
	if raw, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status"); !strings.Contains(string(raw), "\nPPid:\t"+strconv.Itoa(f.cmd.Process.Pid)+"\n") {
		f.t.Fatalf("process %d is not this hive's engine", pid)
	}
	return pid
}

// #290: while the video engine hangs, a hive with cameras answers /healthz and `hive
// status` at once: neither waits for the poll of the cameras, which waits for the engine.
// The engine is replaced after about a minute, and the owner can read that.
func TestAHiveAnswersWhileItsEngineHangs(t *testing.T) {
	withStandIn(t, "")
	paths, api := dataDir(t)
	st, err := openStore(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	const url = "rtsp://127.0.0.1:9/main" // nobody there: the poll asks the engine all the same
	c, err := camera.New(camera.Spec{Name: "Door", Source: camera.Source{Kind: camera.SourceRTSP, Address: url},
		Streams: map[camera.Stream]camera.StreamSpec{camera.Main: {URL: url}, camera.Sub: {URL: url}}}, time.Now())
	if err == nil {
		err = st.Cameras().Put(t.Context(), c)
	}
	pushTURN(t, st)
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	f := &foreground{t: t, paths: paths, api: api}
	f.start()
	f.until("the engine and the API", func() bool { return enginetest.PID(f.engineDir()) != 0 && f.answers() })
	engine := f.engine()
	began := time.Now()
	if err := syscall.Kill(engine, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) { // more than a poll and the pause after it
		asked := time.Now()
		if !f.answers() {
			t.Fatal("/healthz fails")
		}
		if took := time.Since(asked); took > 2*time.Second {
			t.Fatalf("/healthz took %v", took)
		}
	}
	status := func() string {
		var out bytes.Buffer
		runStatus(running, version.Info{}, paths, &out, io.Discard)
		return out.String()
	}
	if s := status(); !strings.Contains(s, "hive: ") || strings.Contains(s, "not answering") {
		t.Fatalf("hive status:\n%s", s)
	}
	if testing.Short() {
		return
	}
	if err := os.Remove(filepath.Join(f.engineDir(), "mediamtx.yml")); err != nil {
		t.Fatal(err)
	}
	replaced := func() bool { now := enginetest.PID(f.engineDir()); return now != 0 && now != engine }
	for end := began.Add(100 * time.Second); !replaced(); time.Sleep(200 * time.Millisecond) { // a minute of questions, 10 s to end
		if time.Now().After(end) {
			t.Fatalf("the engine that hangs is not replaced\n%s", f.log)
		}
	}
	if took := time.Since(began); took < 50*time.Second {
		t.Errorf("replaced after %v", took)
	}
	if !f.engineHasTURN() {
		t.Error("the engine after a hang has no TURN server")
	}
	f.until("an engine that answers", func() bool { return !strings.Contains(status(), "has not answered for") })
	if s := status(); !strings.Contains(s, "video engine restarted by the hive ") || strings.Contains(s, "NOT RECORDING") {
		t.Errorf("hive status:\n%s", s)
	}
	_ = f.cmd.Process.Signal(syscall.SIGTERM)
	f.stopped()
	st, err = openStore(t.Context(), paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	log, err := st.Actions().Recent(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if all, _ := json.Marshal(log); bytes.Contains(all, []byte(turnPassword)) || strings.Contains(f.log.String(), turnPassword) {
		t.Error("the TURN password is in a log")
	}
	hung := slices.DeleteFunc(log, func(a store.Action) bool { return a.Action != "engine.hung_restarted" })
	if len(hung) != 1 || hung[0].Actor != "hive" {
		t.Errorf("in the action log: %+v", hung)
	}
}
