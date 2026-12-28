package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/kardianos/service"

	"github.com/camhive/hive/internal/hiveagent"
	"github.com/camhive/hive/internal/hiveapp"
	"github.com/camhive/hive/internal/hiveconfig"
	"github.com/camhive/hive/internal/ingest"
	"github.com/camhive/hive/internal/update"
	"github.com/camhive/hive/internal/version"
)

// hive-updater runs its own copy of the hive (ADR-0018), so this command
// may be an older binary than the hive it reports on (#109). It asks the
// running hive over the loopback /healthz that the updater checks it with.

// runStatus prints the service state, then what the running hive says. A
// hive in the foreground (`hive run`) answers without a service; the
// exit code still says the service could not be read.
func runStatus(status func() (service.Status, error), self version.Info, paths hiveconfig.Paths, stdout, stderr io.Writer) int {
	code := 0
	if st, err := status(); err != nil {
		fmt.Fprintln(stderr, err)
		code = 1
	} else {
		fmt.Fprintln(stdout, statusString(st))
	}
	if l := moveLine(paths.Data); l != "" {
		fmt.Fprintln(stdout, l)
	}
	reportHive(context.Background(), stdout, stderr, self, paths)
	return code
}

// reportHive prints what the running hive says about itself.
func reportHive(ctx context.Context, w, stderr io.Writer, self version.Info, paths hiveconfig.Paths) {
	cfg := hiveConfig(paths, stderr)
	h, err := askHive(ctx, cfg.ListenAddr)
	if err != nil {
		fmt.Fprintln(w, "hive: not answering on", cfg.ListenAddr)
		return
	}
	fmt.Fprintln(w, "hive:", h.Version)
	if nr := h.NotRecording; nr != nil { // #172
		fmt.Fprintf(w, "NOT RECORDING since %s: %s (%s)\n", nr.Since.Local().Format("2006-01-02 15:04 -07:00"), nr.Reason, nr.Detail)
	}
	if e := h.Engine; e != nil {
		printEngine(w, *e)
	}
	if u := h.Updates; u != nil {
		printUpdates(w, *u)
	}
	printOlder(w, self, h.Version)
	for _, l := range lanLines(hiveagent.LANAddrs(), cfg.TLSListenAddr) {
		fmt.Fprintln(w, l)
	}
}

// lanLines are the addresses a browser on the LAN opens the hive at
// (ADR-0023), one per private address, with the TLS listener's port; none
// without a TLS listener.
func lanLines(addrs []string, tlsListen string) []string {
	_, port, err := net.SplitHostPort(tlsListen)
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		out = append(out, "lan: https://"+net.JoinHostPort(a, port))
	}
	return out
}

// sourceRepo is the repository of this module: the export (ADR-0014) renames the
// module, so a release names the public one, and a build from the development
// repository names that and no public commit that does not exist.
const sourceRepo = "https://github.com/camhive/hive"

// howToCheck says how to build a release again and compare.
const howToCheck = "https://github.com/camhive/hive/blob/main/BUILD.md"

// reportVersion prints this binary's version, which may be older than
// what runs, and the running hive's when one answers.
func reportVersion(ctx context.Context, w, stderr io.Writer, self version.Info, paths hiveconfig.Paths) {
	fmt.Fprintln(w, "camhive-hive", self, "(this binary)")
	if self.Commit != "" { // of GoReleaser; a local build knows none
		fmt.Fprintf(w, "built from: %s/commit/%s\nhow to check a release: %s\n", sourceRepo, self.Commit, howToCheck)
	}
	h, err := askHive(ctx, hiveAddr(paths, stderr))
	if err != nil {
		return
	}
	fmt.Fprintln(w, "running hive:", h.Version)
	printOlder(w, self, h.Version)
}

func printUpdates(w io.Writer, u hiveapp.UpdateReports) {
	if u.Last != nil {
		printLast(w, *u.Last)
	}
	if r := u.LastRestart; r != nil {
		printRestart(w, *r)
	}
	if p := u.PutOff; p != nil {
		why := map[string]string{"starting": "the hive has just started", "no_answer": "the hive does not answer hive-updater",
			"held": "it kept standing still on this machine, and the running version has not shown yet that it does not"}[p.Reason]
		why = cmp.Or(why, p.Reason) + "; next try by " + p.Until.Local().Format("15:04")
		if p.Reason == "disk" { // true while the hive waits and after it: this is read from both
			why = "the hive's data disk was missing; it is tried again when the disk is back, and installed without comparing cameras if it stays away for a day"
		}
		fmt.Fprintf(w, "update to %s put off: %s\n", p.Version, why)
	}
	if u.Available != "" {
		fmt.Fprintln(w, "update on offer:", u.Available)
	}
	if u.NeedsPackage != "" {
		fmt.Fprintln(w, "needs a package install:", u.NeedsPackage)
	}
}

// printEngine says that the video engine hung or took no camera, or does so now (#290,
// #294).
func printEngine(w io.Writer, e hiveapp.EngineHangs) {
	if e.Silent > 0 {
		fmt.Fprintf(w, "the video engine has %s for %s\n", engineTrouble(e.Why), time.Duration(e.Silent)*time.Second)
	}
	often := ""
	if e.Restarts > 1 {
		often = fmt.Sprintf("; %d times in the last hour", e.Restarts)
	}
	fmt.Fprintf(w, "video engine restarted by the hive %s: it had %s for %s%s\n",
		e.Last.At.Local().Format("2006-01-02 15:04 -07:00"), engineTrouble(e.Last.Why), time.Duration(e.Last.Silent)*time.Second, often)
}

func engineTrouble(why ingest.Trouble) string {
	if why == ingest.NoCamera {
		return "taken no camera"
	}
	return "not answered"
}

// printLast says what the last update came to.
func printLast(w io.Writer, l hiveapp.LastUpdate) {
	fmt.Fprintf(w, "last update: %s -> %s, %s %s\n", l.From, l.To, strings.ReplaceAll(strings.TrimPrefix(l.Action, "update."), "not_rolled_back", "does not run well and stays"), l.At.Local().Format("2006-01-02 15:04 -07:00"))
	if l.Reason != "" {
		fmt.Fprintf(w, "not rolled back to %s: %s\n", l.From, notBack(l.Reason))
	}
	if l.NotCompared != "" {
		why := map[string]string{"crashing": " kept stopping", "no_answer": " did not answer hive-updater", "waits_for_disk": " waited for its data disk for a day"}[l.NotCompared]
		fmt.Fprintf(w, "cameras not compared (%s%s): check that they record\n", l.From, cmp.Or(why, ": "+l.NotCompared))
	}
	for _, c := range l.Cameras {
		why := cmp.Or(c.Reason, "no reason given")
		if c.SameRule {
			why += "; " + l.From + " has the same rule"
		}
		fmt.Fprintf(w, "not recording with %s: %s (%s)\n", l.To, c.Camera, why)
	}
}

// notBack says why a version that does not run well was not taken back.
func notBack(reason string) string {
	const restarted = "; this version keeps standing still, hive-updater restarts it, and a newer version will replace it"
	return cmp.Or(map[string]string{
		"crashing":    "that version kept stopping" + restarted,
		"no_answer":   "that version did not answer hive-updater" + restarted,
		"not_written": "hive-updater cannot write to its directory; it tries again every half minute, check the disk",
		"no_version":  "that version is not stored any more; a newer version will replace this one",
	}[reason], reason)
}

// printRestart says that hive-updater ended a hive that stood still (#283).
func printRestart(w io.Writer, r hiveapp.WatchdogRestart) {
	why := "the hive had not answered for "
	if r.Part != "" {
		why = "a part of the hive (" + r.Part + ") stood still for "
	}
	fmt.Fprintf(w, "restarted by hive-updater %s: %s%s\n", r.At.Local().Format("2006-01-02 15:04 -07:00"), why, time.Duration(r.Seconds)*time.Second)
	if r.GaveUp {
		fmt.Fprintln(w, "hive-updater stopped restarting it for a while: it had hung again after three restarts in an hour")
	}
}

func printOlder(w io.Writer, self version.Info, running string) {
	if older(self, running) {
		fmt.Fprintf(w, "this command: %s, older than the running hive; hive-updater runs its own copy\n", self)
	}
}

// hiveAddr is the hive's loopback API address from hive.yaml, or the
// default for a user who cannot read it.
func hiveAddr(paths hiveconfig.Paths, stderr io.Writer) string {
	return hiveConfig(paths, stderr).ListenAddr
}

// hiveConfig is hive.yaml, or the default listeners for a user who cannot
// read it (it is 0600); stderr says so.
func hiveConfig(paths hiveconfig.Paths, stderr io.Writer) hiveconfig.Config {
	cfg, err := hiveconfig.Read(paths)
	if err != nil {
		fmt.Fprintln(stderr, "hive.yaml not readable, tried the default", hiveconfig.DefaultListenAddr, "(run as root / Administrator to use its listen_addr)")
		return hiveconfig.Config{ListenAddr: hiveconfig.DefaultListenAddr, TLSListenAddr: hiveconfig.DefaultTLSListenAddr}
	}
	return cfg
}

// askHive asks the hive at addr for its /healthz. addr is listen_addr,
// which hiveconfig accepts only as a loopback address, or its default.
func askHive(ctx context.Context, addr string) (hiveapp.Health, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil) //nolint:gosec // loopback listen_addr, see above
	if err != nil {
		return hiveapp.Health{}, err
	}
	res, err := http.DefaultClient.Do(req) //nolint:gosec // loopback listen_addr, see above
	if err != nil {
		return hiveapp.Health{}, err
	}
	defer func() { _ = res.Body.Close() }()
	var h hiveapp.Health
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&h); err != nil || h.Status != "ok" {
		return hiveapp.Health{}, errors.New("no hive answers there")
	}
	return h, nil
}

// older reports whether self is an older release than running, which a
// hive prints as "1.2.3 (commit, date)". Dev builds compare as neither.
func older(self version.Info, running string) bool {
	mine, err := update.ParseVersion(self.Version)
	if err != nil {
		return false
	}
	theirs, err := update.ParseVersion(strings.TrimSpace(strings.SplitN(running, " ", 2)[0]))
	return err == nil && mine.Compare(theirs) < 0
}
