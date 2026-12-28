package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Pulse is the hive's answer to whether its parts still move, on /livez
// (ADR-0018, amendment 2026-12-27). Both sides use this type, and they may be of
// different versions: only add to it.
type Pulse struct {
	Stalled string   `json:"stalled,omitempty"`   // the part that stands still; "" when all move
	Seconds int      `json:"stalled_s,omitempty"` // for how long
	Busy    []string `json:"busy,omitempty"`      // the long tasks that run
}

// PulseFunc asks the running Hive for its pulse; ErrNoPulse when it answers and
// cannot say.
type PulseFunc func(ctx context.Context) (Pulse, error)

// ErrNoPulse is the answer of a Hive without /livez: one up to v0.1.13, or one
// that waits for its data disk.
var ErrNoPulse = errors.New("update: the hive does not say whether it moves")

// pulseTimeout is how long a Hive may take to answer. It reads a few times from
// memory; the rest is a computer that is short of processor time and memory.
const pulseTimeout = 10 * time.Second

// HTTPPulse asks the Hive's loopback API (e.g. http://127.0.0.1:16016).
func HTTPPulse(base string, client *http.Client) PulseFunc {
	if client == nil {
		client = &http.Client{Timeout: pulseTimeout}
	}
	return func(ctx context.Context) (Pulse, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/livez", nil)
		if err != nil {
			return Pulse{}, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return Pulse{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusNotFound {
			return Pulse{}, ErrNoPulse
		}
		if resp.StatusCode != http.StatusOK {
			return Pulse{}, fmt.Errorf("update: /livez: http %d", resp.StatusCode)
		}
		var p Pulse
		err = json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&p)
		return p, err
	}
}
