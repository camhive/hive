package store_test

import (
	"context"
	"encoding/json"
	"testing"
)

// PutDurable stores like Put (the durability itself, a write on disk
// before the return, is SQLite's synchronous FULL and is not provable
// without cutting the power).
func TestPutDurableStoresTheDocumentLikePut(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if err := s.CloudState().PutDurable(ctx, "revocations", json.RawMessage(`{"sessions":[]}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.CloudState().Put(ctx, "keys", json.RawMessage(`{"keys":{}}`)); err != nil {
		t.Fatalf("an ordinary write after a durable one: %v", err)
	}
	raw, _, err := s.CloudState().Get(ctx, "revocations")
	if err != nil || string(raw) != `{"sessions":[]}` {
		t.Fatalf("stored = %s %v", raw, err)
	}
	if err := s.CloudState().PutDurable(ctx, "revocations", json.RawMessage(`{`)); err == nil {
		t.Fatal("invalid JSON must be refused")
	}
}

// go test -run x -bench CloudStatePut ./internal/store/: the cost of the
// durable write on this machine's disk.
func BenchmarkCloudStatePut(b *testing.B) {
	doc := json.RawMessage(`{"sessions":[{"session_id":"ses_0123456789abcdef","until":"2026-12-30T10:00:00Z"}]}`)
	for _, c := range []struct {
		name    string
		durable bool
	}{{"normal", false}, {"durable", true}} {
		b.Run(c.name, func(b *testing.B) {
			s := open(b)
			ctx := context.Background()
			for b.Loop() {
				put := s.CloudState().Put
				if c.durable {
					put = s.CloudState().PutDurable
				}
				if err := put(ctx, "revocations", doc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
