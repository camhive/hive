package hiveagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/store"
)

// #226, ADR-0025 decision 4: every byte that leaves the house of a person,
// and of the motion before. The Event on the Hive has the box and the
// confidence; what the cloud gets has neither, whatever the Event carries.
func TestWhatLeavesTheHouseOfAPerson(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hive.db"), bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cam, _ := camera.New(camera.Spec{Name: "Front door", Source: camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://x/m"}}, time.Now())
	if err := st.Cameras().Put(t.Context(), cam); err != nil {
		t.Fatal(err)
	}
	var home atomic.Bool
	ag := hiveagent.New(hiveagent.Deps{Store: st, Verifier: auth.NewVerifier("hv_1", nil), Version: "0.1.0", AtHome: home.Load})
	l := &cloudLink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx, l.emit, time.Hour)

	zone := time.FixedZone("CET", 3600)
	began := time.Date(2026, 12, 24, 18, 0, 1, 250_000_000, zone)
	motion := store.Event{ID: 41, Camera: string(cam.ID), Kind: "motion", At: began, Data: json.RawMessage(`{"source":"frames"}`)}
	person := store.Event{ID: 42, Camera: string(cam.ID), Kind: "object.person", At: began.Add(2 * time.Second),
		Data: json.RawMessage(`{"episode":41,"class":"person","confidence":0.91,"box":[0.1,0.2,0.3,0.9]}`)}
	ag.PromptStart(motion, true)
	ag.PromptPerson(person, motion)
	ag.PromptStart(motion, false) // the promise taken back
	home.Store(true)
	ag.PromptPerson(person, motion)
	l.connect()
	ag.Emit("camera.online", nil)
	waitNames(t, l, 5)

	head := func(name, at string) string {
		return `{"name":"` + name + `","at":"2026-12-24T17:00:` + at + `Z","data":{"camera":"` + string(cam.ID) + `","camera_name":"Front door","data":`
	}
	who := head("object.person", "03.25") + `{"class":"person","episode":41,"episode_at":"2026-12-24T17:00:01.25Z"},"event_id":42`
	for i, want := range []string{
		head("motion", "01.25") + `{"source":"frames"},"event_id":41,"watched":true}}`,
		who + `}}`,
		head("motion", "01.25") + `{"source":"frames"},"event_id":41}}`,
		who + `,"quiet":true}}`,
	} {
		if got, _ := json.Marshal(l.got[i]); string(got) != want {
			t.Errorf("message %d is\n%s\nwant\n%s", i, got, want)
		}
	}
}
