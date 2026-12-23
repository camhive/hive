package hiveagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/protocol"
	"github.com/camhive/hive/internal/store"
)

// Revocations on the hive (ADR-0008, amendment for #187): session.revoke
// refuses a session's tokens at once and stores the revocations the
// verifier keeps under StateRevocations, on disk before it answers, so a
// restarted hive refuses them before it admits any token, with or without
// the cloud. Each write keeps only entries within auth.RevocationSlack of
// their until, so the stored copy stays small.

// StateRevocations is the cloud-state key of the stored revocations.
const StateRevocations = "revocations"

// copyState is what the stored revocations are worth against the verifier's.
type copyState int

const (
	copyGood       copyState = iota // the stored copy holds what the verifier holds
	copyStale                       // a write failed: the next write brings it in step
	copyUnreadable                  // unreadable at start: the verifier holds only what came since, so only a license.set (sent after every revocation) may rewrite it
)

// revocationsDoc is the stored shape: a list, like the session.revoke
// arguments it is made of.
type revocationsDoc struct {
	Sessions []revocation `json:"sessions"`
}

type revocation struct {
	SessionID string    `json:"session_id"`
	Until     time.Time `json:"until"`
}

func (a *Agent) sessionRevoke(ctx context.Context, args json.RawMessage) protocol.Result {
	var in revocation
	if r := decodeArgs(args, &in); r != nil {
		return *r
	}
	if in.SessionID == "" {
		return protocol.Fail(protocol.ErrCodeInvalid, "session_id is required")
	}
	if in.Until.IsZero() {
		in.Until = a.d.Now().Add(auth.MaxOfflineTTL) // the cloud always sends it; without, outlive any token
	}
	if a.d.Verifier == nil {
		return protocol.Fail(protocol.ErrCodeNotReady, "verifier not available")
	}
	a.revMu.Lock()
	changed := a.d.Verifier.Revoke(in.SessionID, in.Until) // refused from now on, stored or not
	var r *protocol.Result
	if a.revCopy != copyUnreadable && (changed || a.revCopy == copyStale) {
		r = a.storeRevocations(ctx)
	}
	a.revMu.Unlock()
	if r != nil {
		return *r // refused in memory; stored with the next revocation or license.set
	}
	if changed {
		a.record(ctx, "session.revoke", in.SessionID, map[string]any{"until": in.Until})
	}
	return protocol.Succeed(nil)
}

// storeRevocations writes the verifier's revocations durably and tracks
// whether the stored copy matches them; a.revMu held.
func (a *Agent) storeRevocations(ctx context.Context) *protocol.Result {
	if r := a.requireStore(); r != nil {
		a.revCopy = max(a.revCopy, copyStale)
		return r
	}
	if err := a.d.Store.CloudState().PutDurable(ctx, StateRevocations, revocationsOf(a.d.Verifier.Revocations())); err != nil {
		a.revCopy = max(a.revCopy, copyStale)
		r := protocol.Fail(protocol.ErrCodeInternal, err.Error())
		return &r
	}
	a.revCopy = copyGood
	return nil
}

// repairRevocations rewrites a stored copy that was unreadable at start or
// failed to be written, once the cloud has brought the hive in step (a
// license.set: the cloud sends every revocation before it, ADR-0008). It
// is the only writer of a copy that was unreadable: until then a restart
// finds it unreadable again and withholds the license again.
func (a *Agent) repairRevocations(ctx context.Context) {
	if a.d.Verifier == nil {
		return
	}
	a.revMu.Lock()
	defer a.revMu.Unlock()
	if a.revCopy == copyGood {
		return
	}
	if r := a.storeRevocations(ctx); r != nil {
		a.log.Warn("stored revocations not repaired", "code", r.Error, "message", r.Message)
		return
	}
	a.log.Info("stored revocations rewritten")
}

// revocationsOf is the stored document for the verifier's revocations,
// sorted so the same set always gives the same bytes.
func revocationsOf(in map[string]time.Time) json.RawMessage {
	doc := revocationsDoc{Sessions: make([]revocation, 0, len(in))}
	for id, until := range in {
		doc.Sessions = append(doc.Sessions, revocation{SessionID: id, Until: until.UTC()})
	}
	slices.SortFunc(doc.Sessions, func(a, b revocation) int { return strings.Compare(a.SessionID, b.SessionID) })
	raw, _ := json.Marshal(doc)
	return raw
}

// errRevocationsUnreadable means the stored revocations exist but cannot be
// read: the hive cannot tell which sessions were revoked.
var errRevocationsUnreadable = errors.New("hiveagent: stored revocations unreadable")

// parseRevocations reads the stored document; no document is no revocation.
func parseRevocations(raw json.RawMessage, err error) (map[string]time.Time, error) {
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil // a new hive, or one upgraded from a version that kept them in memory only
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRevocationsUnreadable, err)
	}
	var doc revocationsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: %w", errRevocationsUnreadable, err)
	}
	out := make(map[string]time.Time, len(doc.Sessions))
	for _, r := range doc.Sessions {
		if r.SessionID == "" || r.Until.IsZero() {
			return nil, fmt.Errorf("%w: entry without session or until", errRevocationsUnreadable)
		}
		out[r.SessionID] = r.Until
	}
	return out, nil
}

// Restore applies what the hive stored from the cloud at start, before the
// local API or the relay path admits a token: first the revocations, then
// the license. Stored revocations that cannot be read leave the license
// out too, until the cloud has sent a fresh one: offline tokens wait for
// the cloud's Sync, which sends the revocations first (ADR-0008), and the
// plan's local features fall back to the Free seed meanwhile; online
// tokens are bounded by their 15 minutes and the owner's local sign-in
// still works. Revocations that arrive meanwhile hold in memory; the next
// license.set writes them all, and only it.
func (a *Agent) Restore(ctx context.Context) {
	if a.d.Store == nil || a.d.Verifier == nil {
		return
	}
	raw, _, err := a.d.Store.CloudState().Get(ctx, StateRevocations)
	revoked, err := parseRevocations(raw, err)
	if err != nil {
		a.revMu.Lock()
		a.revCopy = copyUnreadable
		a.revMu.Unlock()
		a.log.Error("stored revocations cannot be read; offline tokens are refused and the plan's local features wait until the cloud has sent them again", "err", err)
		return
	}
	a.d.Verifier.RevokeAll(revoked)
	a.loadLicense(ctx)
}
