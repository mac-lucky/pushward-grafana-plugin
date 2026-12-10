package bridge

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mac-lucky/pushward-integrations/shared/pushward"
	"github.com/mac-lucky/pushward-integrations/shared/testutil"
)

// appAlertKey is the key the PushWard apps (iOS 1.36.0, Android 1.10.0) file
// a push under when they work out whether an alert still fires: its alert
// name, then the first of these labels that is set, else its fingerprint.
// The newest push under a key decides, firing unless its body starts with
// Resolved and the dot separator. ok is false for a push with none of them:
// the apps then key it by its own id, so nothing that follows can resolve it.
func appAlertKey(notif map[string]any) (key string, ok bool) {
	md, _ := notif["metadata"].(map[string]any)
	name, named := md["alert_name"].(string)
	if !named {
		name, _ = md["alertname"].(string)
	}
	for _, k := range []string{"instance", "pod", "job", "job_name", "container", "service", "namespace"} {
		if v, _ := md[k].(string); v != "" {
			return name + "/" + v, true
		}
	}
	if fp, ok := md["fingerprint"].(string); ok {
		return name + "/" + fp, true
	}
	return "", false
}

// stillFiring is what the apps count as firing after notifs, oldest first.
func stillFiring(notifs []map[string]any) []string {
	latest := map[string]string{}
	var order []string
	for i, n := range notifs {
		key, ok := appAlertKey(n)
		if !ok {
			key = "unknown-" + strconv.Itoa(i)
		}
		if _, seen := latest[key]; !seen {
			order = append(order, key)
		}
		latest[key], _ = n["body"].(string)
	}
	var firing []string
	for _, k := range order {
		if !strings.HasPrefix(latest[k], "Resolved · ") {
			firing = append(firing, k)
		}
	}
	return firing
}

// alertMode reports whether the apps draw a source whose notifications are
// notifs, oldest first, by alert, with a firing count: its newest names an
// alert. Otherwise they list it by thread and count nothing as firing.
func alertMode(notifs []map[string]any) bool {
	if len(notifs) == 0 {
		return false
	}
	md, _ := notifs[len(notifs)-1]["metadata"].(map[string]any)
	_, named := md["alert_name"]
	_, legacy := md["alertname"]
	return named || legacy
}

// instanceAlert is HighCPU firing on node, with the given fingerprint.
func instanceAlert(node, fp string) alert {
	return alert{
		Status:      alertStatusFiring,
		Fingerprint: fp,
		Labels:      map[string]string{"alertname": "HighCPU", "severity": "critical", "instance": node + ":9100", "job": "node"},
		Annotations: map[string]string{"summary": "CPU is high on " + node},
		Values:      map[string]float64{"B": 97},
	}
}

func resolvedInstance(node, fp string) alert {
	a := instanceAlert(node, fp)
	a.Status = alertStatusResolved
	a.Annotations = map[string]string{"summary": "CPU back to normal on " + node}
	a.Values = map[string]float64{"B": 41}
	return a
}

// The plugin pushes once when an alert name starts firing, built from the
// instance that fired first, and once when its last instance resolves, built
// from that one, or from nothing but the name when the backstop ends it. The
// resolved push carries the identity the firing push went out with, so the
// apps file both under one key and stop counting the alert as firing.
func TestResolvedPushPairsWithFiringPush(t *testing.T) {
	notifyOnly := Config{ActivityMode: ActivityModeLabeled, SeverityLabel: "severity", DefaultSeverity: "warning"}
	alsoNotify := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	ctx := context.Background()

	cases := []struct {
		name string
		cfg  Config
		// refuse answers a create of the Live Activity with a 422.
		refuse func(n int32) bool
		run    func(b *Bridge)
	}{
		{"last instance to resolve fired second", alsoNotify, nil, func(b *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
		}},
		{"last instance to resolve fired second, no Live Activity", notifyOnly, nil, func(b *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
		}},
		{"alertmanager backstop", alsoNotify, nil, func(b *Bridge) {
			b.grafanaClient = resolvingResolver{resolve: func() {}}
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.checkAlertStates(ctx)
			// Grafana's late resolve changes nothing on the devices.
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}},
		{"alertmanager backstop, no Live Activity", notifyOnly, nil, func(b *Bridge) {
			b.grafanaClient = resolvingResolver{resolve: func() {}}
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.checkAlertStates(ctx)
		}},
		{"alertmanager backstop, alert without an instance label", notifyOnly, nil, func(b *Bridge) {
			b.grafanaClient = resolvingResolver{resolve: func() {}}
			a := firingAlert()
			a.Labels = map[string]string{"alertname": "HighCPU", "severity": "critical"}
			b.handleFiring(ctx, a, nil)
			b.checkAlertStates(ctx)
		}},
		{"create refused, the next webhook leads with another instance", alsoNotify, func(n int32) bool { return n == 1 }, func(b *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil) // refused, pushed
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil) // created, no push
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
		}},
		{"create refused for good, another instance resolves first", alsoNotify, func(int32) bool { return true }, func(b *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil) // refused, pushed
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil) // refused again
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var creates atomic.Int32
			s := newStubServerFunc(t, func(path string) int {
				if path == "/activities" && tc.refuse != nil && tc.refuse(creates.Add(1)) {
					return http.StatusUnprocessableEntity
				}
				return http.StatusOK
			})
			b := newTestBridge(t, s.URL, nil, tc.cfg)

			tc.run(b)

			var notifs []map[string]any
			for _, r := range s.notifications() {
				notifs = append(notifs, r.body)
			}
			if len(notifs) != 2 {
				t.Fatalf("got %d pushes, want firing + resolved: %v", len(notifs), notifs)
			}
			if body, _ := notifs[1]["body"].(string); !strings.HasPrefix(body, "Resolved · ") {
				t.Fatalf("second push body = %q, want the resolved push", body)
			}
			firingKey, ok := appAlertKey(notifs[0])
			if !ok {
				t.Fatalf("firing push metadata %v names no alert instance", notifs[0]["metadata"])
			}
			if key, _ := appAlertKey(notifs[1]); key != firingKey {
				t.Errorf("resolved push filed under %q, firing push under %q\nfiring metadata:   %v\nresolved metadata: %v",
					key, firingKey, notifs[0]["metadata"], notifs[1]["metadata"])
			}
			if firing := stillFiring(notifs); len(firing) != 0 {
				t.Errorf("the apps count %v as firing after the resolve", firing)
			}
		})
	}
}

// The paths where the plugin stops tracking an alert before its resolve: a
// restart (a settings save, a Grafana restart, an upgrade), End on the
// Activities page, the stale sweep. Whichever instance resolves first, the
// apps end up counting nothing as firing. A resolved push goes out once per
// alert, as when it is tracked, and not at all after End; what else the
// apps need goes to the inbox only, without a push.
func TestResolvedPushPairsAfterTrackingLost(t *testing.T) {
	notifyOnly := Config{ActivityMode: ActivityModeLabeled, SeverityLabel: "severity", DefaultSeverity: "warning"}
	alsoNotify := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	ctx := context.Background()
	slug := makeSlug("HighCPU")
	sweep := func(b *Bridge) {
		b.mu.Lock()
		b.active["HighCPU"].lastSeen = time.Now().Add(-time.Hour)
		b.mu.Unlock()
		b.sweepStale(ctx, time.Minute)
	}

	cases := []struct {
		name string
		cfg  Config
		// run gets the bridge and restart, which hands back a new one on the
		// same server, as a settings save does.
		run   func(b *Bridge, restart func() *Bridge)
		want  int // pushes that alert: the firing ones and the resolved ones
		quiet int // resolved rows sent to the inbox only
	}{
		{"restart, no Live Activity", notifyOnly, func(b *Bridge, restart func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			restart().handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 2, 0},
		{"restart, the other instance resolves first", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b = restart()
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 2, 1},
		{"restart, the other instance resolves first, no Live Activity", notifyOnly, func(b *Bridge, restart func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b = restart()
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 2, 1},
		{"End, then the other instance resolves first", alsoNotify, func(b *Bridge, _ func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b.Forget(ctx, slug)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 1, 1},
		{"restart, End, then the other instance resolves first", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b = restart()
			b.Forget(ctx, slug)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 1, 2},
		{"End, then the alert fires again led by another instance", alsoNotify, func(b *Bridge, _ func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.Forget(ctx, slug)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
		}, 3, 0},
		{"End, then one instance resolves as another fires in the same payload", alsoNotify, func(b *Bridge, _ func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.Forget(ctx, slug)
			w := &webhook{noRetract: map[string]bool{alertCollapseID("HighCPU"): true}}
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), w)
			b.sendRows(ctx, w)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
		}, 3, 0},
		{"stale sweep, then the other instance resolves first", alsoNotify, func(b *Bridge, _ func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			sweep(b)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 2, 0},
		{"stale sweep, no Live Activity", notifyOnly, func(b *Bridge, _ func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			sweep(b)
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 2, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStubServer(t)
			restart := func() *Bridge { return newTestBridge(t, s.URL, nil, tc.cfg) }

			tc.run(restart(), restart)

			var notifs []map[string]any
			var pushed, quiet int
			for _, r := range s.notifications() {
				notifs = append(notifs, r.body)
				if r.body["push"] == false {
					quiet++
				} else {
					pushed++
				}
			}
			if pushed != tc.want || quiet != tc.quiet {
				t.Errorf("got %d pushes and %d inbox-only rows, want %d and %d: %v", pushed, quiet, tc.want, tc.quiet, notifs)
			}
			if firing := stillFiring(notifs); len(firing) != 0 {
				t.Errorf("the apps count %v as firing after the resolve\nnotifications: %v", firing, notifs)
			}
		})
	}
}

// A restart with a contact point grouped by alert name, Grafana's default:
// every webhook lists all instances of the alert, the resolved ones next to
// those still firing, so the plugin tracks the alert again and pushes under
// whichever instance leads, while the firing push from before the restart
// named another. Each instance that fired before the restart adds a resolved
// row under its own identity when it resolves, so the apps end up counting
// nothing as firing. An instance that started after the restart needs none:
// no push from before can name it.
func TestResolvedPushPairsAfterRestartInGroupedWebhooks(t *testing.T) {
	notifyOnly := Config{ActivityMode: ActivityModeLabeled, SeverityLabel: "severity", DefaultSeverity: "warning"}
	alsoNotify := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	ctx := context.Background()
	restartAt := time.Now()
	// Start times as Grafana sends them: before the restart, or after it.
	old := restartAt.Add(-time.Hour).UTC().Format(time.RFC3339)
	late := restartAt.Add(time.Minute).UTC().Format(time.RFC3339)
	firing := func(node, fp, since string) alert {
		a := instanceAlert(node, fp)
		a.StartsAt = since
		return a
	}
	resolved := func(node, fp, since string) alert {
		a := resolvedInstance(node, fp)
		a.StartsAt = since
		return a
	}
	send := func(b *Bridge, alerts ...alert) { b.handleAlerts(ctx, alerts) }

	cases := []struct {
		name string
		cfg  Config
		// run gets the bridge, started before any alert fired, and restart,
		// which hands back a new one on the same server started at restartAt.
		run   func(b *Bridge, restart func() *Bridge)
		want  int // pushes that alert: the firing ones and the resolved ones
		quiet int // resolved rows sent to the inbox only
	}{
		{"one instance resolves as the other fires, the resolve listed first", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			send(b, resolved("node-1", "fpA", old), firing("node-2", "fpB", old))
			send(b, resolved("node-2", "fpB", old))
		}, 3, 1},
		{"one instance resolves as the other fires, the firing one listed first", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			send(b, firing("node-2", "fpB", old), resolved("node-1", "fpA", old))
			send(b, resolved("node-2", "fpB", old))
		}, 3, 1},
		{"one instance resolves as the other fires, no Live Activity", notifyOnly, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			send(b, resolved("node-1", "fpA", old), firing("node-2", "fpB", old))
			send(b, resolved("node-2", "fpB", old))
		}, 3, 1},
		{"another instance leads after the restart", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-2", "fpB", old))
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old), firing("node-3", "fpC", late))
			send(b, firing("node-1", "fpA", old), resolved("node-2", "fpB", old), firing("node-3", "fpC", late))
			send(b, resolved("node-1", "fpA", old), resolved("node-3", "fpC", late))
		}, 3, 1},
		{"another instance leads after the restart, no Live Activity", notifyOnly, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-2", "fpB", old))
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old), firing("node-3", "fpC", late))
			send(b, firing("node-1", "fpA", old), resolved("node-2", "fpB", old), firing("node-3", "fpC", late))
			send(b, resolved("node-1", "fpA", old), resolved("node-3", "fpC", late))
		}, 3, 1},
		{"another instance leads after the restart, the last to resolve fired before it", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-2", "fpB", old))
			send(b, firing("node-2", "fpB", old), firing("node-3", "fpC", old))
			b = restart()
			send(b, firing("node-1", "fpA", late), firing("node-2", "fpB", old), firing("node-3", "fpC", old))
			send(b, resolved("node-1", "fpA", late), resolved("node-2", "fpB", old), firing("node-3", "fpC", old))
			send(b, resolved("node-3", "fpC", old))
		}, 3, 2},
		{"End after the restart, then the instances resolve", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-2", "fpB", old))
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b.Forget(ctx, makeSlug("HighCPU"))
			send(b, resolved("node-1", "fpA", old), resolved("node-2", "fpB", old))
		}, 2, 2},
		// The check's resolved push answers node-1, so Grafana's late resolve
		// of node-1 adds no second row.
		{"the alertmanager check ends the alert after the restart, Grafana resolves later", alsoNotify, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-2", "fpB", old))
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			b.grafanaClient = resolvingResolver{resolve: func() {}}
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b.checkAlertStates(ctx)
			send(b, resolved("node-1", "fpA", old), resolved("node-2", "fpB", old))
		}, 3, 1},
		{"the alertmanager check ends the alert after the restart, no Live Activity", notifyOnly, func(b *Bridge, restart func() *Bridge) {
			send(b, firing("node-2", "fpB", old))
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b = restart()
			b.grafanaClient = resolvingResolver{resolve: func() {}}
			send(b, firing("node-1", "fpA", old), firing("node-2", "fpB", old))
			b.checkAlertStates(ctx)
			send(b, resolved("node-1", "fpA", old), resolved("node-2", "fpB", old))
		}, 3, 1},
		{"no restart, one instance resolves as the other fires", alsoNotify, func(b *Bridge, _ func() *Bridge) {
			send(b, firing("node-1", "fpA", late), firing("node-2", "fpB", late))
			send(b, resolved("node-1", "fpA", late), firing("node-2", "fpB", late))
			send(b, resolved("node-2", "fpB", late))
		}, 2, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStubServer(t)
			b := newTestBridge(t, s.URL, nil, tc.cfg)
			b.started = restartAt.Add(-2 * time.Hour)
			restart := func() *Bridge {
				b := newTestBridge(t, s.URL, nil, tc.cfg)
				b.started = restartAt
				return b
			}

			tc.run(b, restart)

			var notifs []map[string]any
			var pushed, quiet int
			for _, r := range s.notifications() {
				notifs = append(notifs, r.body)
				if r.body["push"] == false {
					quiet++
				} else {
					pushed++
				}
			}
			if pushed != tc.want || quiet != tc.quiet {
				t.Errorf("got %d pushes and %d inbox-only rows, want %d and %d: %v", pushed, quiet, tc.want, tc.quiet, notifs)
			}
			if firing := stillFiring(notifs); len(firing) != 0 {
				t.Errorf("the apps count %v as firing after the resolve\nnotifications: %v", firing, notifs)
			}
		})
	}
}

// After a restart, every instance of a big alert resolving at once adds at
// most answerCap notifications, the resolved push included: each one
// counts against the account's quota. A row the server throttles is not
// tried again, so it cannot hold up the rows after it.
func TestResolvedRowsAfterRestartCapped(t *testing.T) {
	ctx := context.Background()
	// rows counts the inbox-only requests; the second one is throttled, and
	// a retry of it would be one more.
	var rows atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path == "/notifications" && body["push"] == false && rows.Add(1) == 2 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	var fire, resolve []alert
	for i := range 100 {
		node, fp := "pod-"+strconv.Itoa(i), "fp"+strconv.Itoa(i)
		a := instanceAlert(node, fp)
		a.StartsAt = old
		fire = append(fire, a)
		r := resolvedInstance(node, fp)
		r.StartsAt = old
		resolve = append(resolve, r)
	}
	newTestBridge(t, srv.URL, nil, cfg).handleAlerts(ctx, fire)
	b := newTestBridge(t, srv.URL, nil, cfg)
	b.started = time.Now()
	b.handleAlerts(ctx, resolve)

	if n := rows.Load(); n != answerCap-1 {
		t.Errorf("got %d inbox-only rows, want %d next to the resolved push, the throttled one not tried again", n, answerCap-1)
	}
}

// A webhook sends the resolved rows it owes after its other calls. With
// Grafana's default grouping all instances of an alert resolve in one
// webhook, and after a restart every one that fired before it owes a row.
// Sent as they came, the rows went out ahead of the last instance's end of
// the Live Activity and its resolved push, and on a slow API used up the
// webhook's deadline before those two, which nothing tries again.
func TestResolvedRowsGoLast(t *testing.T) {
	ctx := context.Background()
	s := newStubServer(t)
	cfg := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	const n = 20
	var fire, resolve []alert
	for i := range n {
		node, fp := "node-"+strconv.Itoa(i), "fp"+strconv.Itoa(i)
		a := instanceAlert(node, fp)
		a.StartsAt = old
		fire = append(fire, a)
		r := resolvedInstance(node, fp)
		r.StartsAt = old
		resolve = append(resolve, r)
	}
	newTestBridge(t, s.URL, nil, cfg).handleAlerts(ctx, fire)
	b := newTestBridge(t, s.URL, nil, cfg)
	b.started = time.Now()
	b.handleAlerts(ctx, fire)
	s.mu.Lock()
	from := len(s.reqs)
	s.mu.Unlock()

	b.handleAlerts(ctx, resolve)

	s.mu.Lock()
	reqs := append([]recordedReq(nil), s.reqs[from:]...)
	s.mu.Unlock()
	ended, pushed, firstRow, rows := -1, -1, -1, 0
	for i, r := range reqs {
		switch {
		case r.method == http.MethodPatch && r.body["state"] == pushward.StateEnded:
			ended = i
		case r.path == "/notifications" && r.body["push"] == false:
			rows++
			if firstRow < 0 {
				firstRow = i
			}
		case r.path == "/notifications":
			pushed = i
		}
	}
	if ended < 0 || pushed < 0 {
		t.Fatalf("got no ENDED update (%d) or no resolved push (%d)", ended, pushed)
	}
	if rows != n-1 {
		t.Errorf("got %d inbox-only rows, want %d", rows, n-1)
	}
	if firstRow < ended || firstRow < pushed {
		t.Errorf("first inbox-only row is call %d, before the ENDED update (call %d) or the resolved push (call %d)", firstRow, ended, pushed)
	}
	var notifs []map[string]any
	for _, r := range s.notifications() {
		notifs = append(notifs, r.body)
	}
	if firing := stillFiring(notifs); len(firing) != 0 {
		t.Errorf("the apps count %v as firing after the resolve", firing)
	}
}

// Rows are not tried again, so the ones a webhook has no time left for are
// not sent, and the delivery log gets one entry with their count, not one
// failure each: it keeps the last 200 entries, and those of a big alert
// would push out the ones that show why the webhook ran out of time.
func TestResolvedRowsOutOfTime(t *testing.T) {
	s := newStubServer(t)
	b := newTestBridge(t, s.URL, nil, Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"})
	dl := &recLog{}
	b.deliveryLog = dl
	w := new(webhook)
	for i := range answerCap {
		w.owe(slog.Default(), resolvedInstance("node-"+strconv.Itoa(i), "fp"+strconv.Itoa(i)), "HighCPU")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	b.sendRows(ctx, w)

	if n := len(s.notifications()); n != 0 {
		t.Errorf("got %d notifications past the deadline, want none", n)
	}
	dl.mu.Lock()
	defer dl.mu.Unlock()
	if len(dl.entries) != 1 || dl.entries[0].ok || !strings.HasPrefix(dl.entries[0].detail, strconv.Itoa(answerCap)+" ") {
		t.Errorf("delivery log = %+v, want one failure that counts the %d rows not sent", dl.entries, answerCap)
	}
}

// A row still goes out ahead of a firing push later in its webhook that the
// apps file under the same alert and instance: after it, the row would be
// the newer of the two and the apps would stop counting the alert as firing.
// Each case reaches the firing push another way.
func TestResolvedRowAheadOfFiringPushUnderItsKey(t *testing.T) {
	ctx := context.Background()
	alsoNotify := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	notifyOnly := Config{ActivityMode: ActivityModeLabeled, SeverityLabel: "severity", DefaultSeverity: "warning"}
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	// Two series of one alert on one node, two disks say: one instance key.
	disk := func(mount, fp string) alert {
		a := instanceAlert("node-1", fp)
		a.Labels["mountpoint"] = mount
		a.StartsAt = old
		return a
	}

	cases := []struct {
		name string
		cfg  Config
		// refuse answers every create of a Live Activity with a 422.
		refuse bool
	}{
		{"push after the Live Activity calls", alsoNotify, false},
		{"push after a refused Live Activity", alsoNotify, true},
		{"push of an alert without a Live Activity", notifyOnly, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStubServerFunc(t, func(path string) int {
				if tc.refuse && path == "/activities" {
					return http.StatusUnprocessableEntity
				}
				return http.StatusOK
			})
			root, data := disk("/", "fpA"), disk("/data", "fpB")
			newTestBridge(t, s.URL, nil, tc.cfg).handleAlerts(ctx, []alert{root})
			b := newTestBridge(t, s.URL, nil, tc.cfg)
			b.started = time.Now()
			resolved := root
			resolved.Status = alertStatusResolved

			b.handleAlerts(ctx, []alert{resolved, data})

			var notifs []map[string]any
			var rows int
			for _, r := range s.notifications() {
				notifs = append(notifs, r.body)
				if r.body["push"] == false {
					rows++
				}
			}
			if rows != 1 {
				t.Errorf("got %d inbox-only rows, want 1: %v", rows, notifs)
			}
			if firing := stillFiring(notifs); len(firing) != 1 || firing[0] != "HighCPU/node-1:9100" {
				t.Errorf("the apps count %v as firing, want the disk still firing\nnotifications: %v", firing, notifs)
			}
		})
	}
}

// The resolved row an untracked resolve adds without a push: the resolved
// notification as the push would be, under the identity it answers, with
// push false and nothing that only a push uses (acknowledge, deep link). A
// duplicate resolve adds no second row. With an encryption key configured,
// valid or not, no row goes: it could carry no metadata, and the pushes it
// would answer carried none.
func TestResolvedRowWithoutPush(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		key  func(t *testing.T, cfg *Config)
		run  func(b *Bridge, restart func() *Bridge)
		rows int
		// from is the instance whose resolve the row is built from: its
		// subtitle and body, as with any resolved push. Its metadata names
		// node-1 either way, the instance the firing push named.
		from string
	}{
		{"after a restart", nil, func(b *Bridge, restart func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b = restart()
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 1, "node-1"},
		{"after End", nil, func(b *Bridge, _ func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b.Forget(ctx, makeSlug("HighCPU"))
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 1, "node-2"},
		{"after a restart, encryption key", func(t *testing.T, cfg *Config) { cfg.E2EKey = mustKey(t) }, func(b *Bridge, restart func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleFiring(ctx, instanceAlert("node-2", "fpB"), nil)
			b = restart()
			b.handleResolved(ctx, resolvedInstance("node-2", "fpB"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 0, ""},
		{"after End, key that does not parse", func(t *testing.T, cfg *Config) {
			cfg.E2EKeyError = "an encryption key is 64 hex characters, got 12"
		}, func(b *Bridge, _ func() *Bridge) {
			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.Forget(ctx, makeSlug("HighCPU"))
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)
		}, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockServer(t, testutil.MockOptions{})
			cfg := ackConfig()
			if tc.key != nil {
				tc.key(t, &cfg)
			}
			dl := &recLog{}
			restart := func() *Bridge {
				b := newTestBridge(t, m.url, nil, cfg)
				b.deliveryLog = dl
				return b
			}

			tc.run(restart(), restart)

			notifs, _ := m.requests(t, http.MethodPost, "/notifications")
			var rows []map[string]any
			for _, n := range notifs {
				if n["push"] == false {
					rows = append(rows, n)
				} else if tc.key != nil && n["metadata"] != nil {
					t.Errorf("push with an encryption key configured carries metadata: %v", n["metadata"])
				}
			}
			if len(rows) != tc.rows {
				t.Fatalf("got %d inbox-only rows, want %d: %v", len(rows), tc.rows, notifs)
			}
			if tc.rows == 0 {
				return
			}
			row, firing := rows[0], notifs[0]
			for _, k := range []string{"title", "thread_id", "collapse_id", "source", "level"} {
				if row[k] != firing[k] {
					t.Errorf("row %s = %v, want the firing push's %v", k, row[k], firing[k])
				}
			}
			if row["subtitle"] != "Grafana · "+tc.from+":9100" || row["body"] != "Resolved · CPU back to normal on "+tc.from {
				t.Errorf("row subtitle/body = %v / %v, want %s's resolve", row["subtitle"], row["body"], tc.from)
			}
			for _, k := range []string{"acknowledge", "tags", "activity_slug"} {
				if v, ok := row[k]; ok {
					t.Errorf("row carries %s %v, which only a push uses", k, v)
				}
			}
			md, _ := row["metadata"].(map[string]any)
			if md["alertname"] != "HighCPU" || md["instance"] != "node-1:9100" || md["fingerprint"] != "fpA" {
				t.Errorf("row metadata = %v, want it filed under node-1, the firing push's instance", md)
			}
			var logged bool
			dl.mu.Lock()
			for _, e := range dl.entries {
				logged = logged || (e.action == "notified" && e.ok && e.detail == "inbox only")
			}
			dl.mu.Unlock()
			if !logged {
				t.Errorf("delivery log %+v has no inbox-only entry", dl.entries)
			}
		})
	}
}

// With the firing push's identity unknown, each instance is answered once,
// by the key the apps file it under, and at most answerCap of them: past
// that no instance gets a row, as each one is a notification on the
// account's quota. Marking it unknown again starts over; with no entry, or
// one whose identity is not unknown (answersOf), answerUnknown answers none:
// such an entry answers only through ownRow and unknownRow.
func TestAnswerUnknown(t *testing.T) {
	b := &Bridge{answered: make(map[string]*answers)}
	if b.answerUnknown("s", &pushIdentity{fingerprint: "fp"}) {
		t.Error("answered under a slug without an entry")
	}
	b.answersOf("s")
	if b.answerUnknown("s", &pushIdentity{fingerprint: "fp"}) {
		t.Error("answered under a slug whose identity is not unknown")
	}
	b.markUnknown("s")
	for i := range answerCap {
		if !b.answerUnknown("s", &pushIdentity{fingerprint: "fp" + strconv.Itoa(i)}) {
			t.Fatalf("instance %d not answered", i)
		}
	}
	for i := answerCap; i < answerCap+10; i++ {
		if b.answerUnknown("s", &pushIdentity{fingerprint: "fp" + strconv.Itoa(i)}) {
			t.Fatalf("instance %d answered past the cap", i)
		}
	}
	if n := len(b.answered["s"].keys); n != answerCap {
		t.Errorf("entry keeps %d instances, want %d", n, answerCap)
	}
	byLabel := &pushIdentity{labels: map[string]string{"pod": "fp0"}, fingerprint: "other"}
	b.markUnknown("s")
	b.answerUnknown("s", &pushIdentity{fingerprint: "fp0"})
	if b.answerUnknown("s", byLabel) {
		t.Error("an instance the apps file under fp0 answered twice")
	}
	b.markUnknown("s")
	if !b.answerUnknown("s", byLabel) {
		t.Error("marked unknown again, the entry still remembers the instances answered before")
	}
}

// An instance that fired before this instance of the plugin started is owed
// a row under its own identity once, unless the push or row the resolve sends
// anyway goes under its key. One that started later, or whose start time
// does not parse, is owed none.
func TestOwnRow(t *testing.T) {
	started := time.Now()
	b := &Bridge{answered: make(map[string]*answers), started: started}
	at := func(node, since string) alert {
		a := instanceAlert(node, "fp-"+node)
		a.StartsAt = since
		return a
	}
	old := started.Add(-time.Minute).Format(time.RFC3339Nano)
	n1 := identityOf(at("node-1", old))

	if b.ownRow("s", at("node-1", old), n1) {
		t.Error("node-1 owed a row besides the push under its own key")
	}
	if !b.ownRow("s", at("node-2", old), n1) {
		t.Error("node-2, firing since before the start, owed no row")
	}
	if b.ownRow("s", at("node-2", old), n1) {
		t.Error("node-2 owed a second row")
	}
	if b.ownRow("s", at("node-3", started.Add(time.Second).Format(time.RFC3339Nano)), n1) {
		t.Error("node-3, firing since after the start, owed a row")
	}
	if b.ownRow("s", at("node-4", "not a time"), n1) {
		t.Error("node-4, with no start time, owed a row")
	}
	if e := b.answered["s"]; e == nil || e.unknown {
		t.Errorf("entry %+v, want one whose identity is not unknown", e)
	}
}

// A resolve handled while the firing push is still pending (another webhook,
// while the Live Activity calls run) sends its resolved push first, and the
// firing push lands after it, the newest under its key. A resolved row under
// the same identity follows it, so the apps do not count the alert as firing.
// That holds when the alert fires again under another instance before the
// push lands, too: the plugin tracks it under that instance then, and its
// resolve answers that one, never the late push.
func TestResolvedRowAfterOvertakenFiringPush(t *testing.T) {
	ctx := context.Background()
	alsoNotify := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	notifyOnly := Config{ActivityMode: ActivityModeLabeled, SeverityLabel: "severity", DefaultSeverity: "warning"}
	send := func(b *Bridge, alerts ...alert) { b.handleAlerts(ctx, alerts) }
	resolveNode1 := func(b *Bridge) { send(b, resolvedInstance("node-1", "fpA")) }
	resolveNode2 := func(b *Bridge) { send(b, resolvedInstance("node-2", "fpB")) }
	sameWebhook := func(b *Bridge) {
		send(b, resolvedInstance("node-1", "fpA"), instanceAlert("node-2", "fpB"))
	}
	nextWebhook := func(b *Bridge) {
		send(b, resolvedInstance("node-1", "fpA"))
		send(b, instanceAlert("node-2", "fpB"))
	}
	resolvedFirst := "Resolved · CPU back to normal on node-1"
	for _, tc := range []struct {
		name   string
		cfg    Config
		refuse bool // PushWard refuses the Live Activity, so the push goes out without one
		// meanwhile runs once the firing push of node-1 reached PushWard and
		// before PushWard took it; after runs once it did.
		meanwhile, after func(b *Bridge)
		// first is the body of what overtakes the firing push of node-1.
		first string
	}{
		{"Live Activity", alsoNotify, false, resolveNode1, nil, resolvedFirst},
		{"Live Activity refused", alsoNotify, true, resolveNode1, nil, resolvedFirst},
		{"no Live Activity", notifyOnly, false, resolveNode1, nil, resolvedFirst},
		{"fires again under another instance in the same webhook", alsoNotify, false, sameWebhook, resolveNode2, resolvedFirst},
		// The push of node-1, kept since PushWard refused its Live Activity,
		// stands for node-2 then: node-2 pushes under its identity, and its
		// resolve answers both.
		{"fires again under another instance in the same webhook, Live Activity refused", alsoNotify, true, sameWebhook, resolveNode2, "CPU is high on node-2"},
		{"fires again under another instance in the same webhook, no Live Activity", notifyOnly, false, sameWebhook, resolveNode2, resolvedFirst},
		{"fires again under another instance in the next webhook", alsoNotify, false, nextWebhook, resolveNode2, resolvedFirst},
		{"fires again under another instance in the next webhook, Live Activity refused", alsoNotify, true, nextWebhook, resolveNode2, resolvedFirst},
		{"fires again under another instance in the next webhook, no Live Activity", notifyOnly, false, nextWebhook, resolveNode2, resolvedFirst},
		{"fires again under another instance, then End", alsoNotify, false, func(b *Bridge) {
			sameWebhook(b)
			b.Forget(ctx, makeSlug("HighCPU"))
		}, resolveNode2, resolvedFirst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				b         *Bridge
				mu        sync.Mutex
				notifs    []map[string]any
				overtaken atomic.Bool
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if r.URL.Path == "/notifications" {
					// The firing push of node-1 gets here only after the
					// webhooks of meanwhile went through.
					if s, _ := body["body"].(string); s == "CPU is high on node-1" && overtaken.CompareAndSwap(false, true) {
						tc.meanwhile(b)
					}
					mu.Lock()
					notifs = append(notifs, body)
					mu.Unlock()
				}
				if tc.refuse && r.URL.Path == "/activities" {
					w.WriteHeader(http.StatusUnprocessableEntity)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)
			b = newTestBridge(t, srv.URL, nil, tc.cfg)

			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			if tc.after != nil {
				tc.after(b)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(notifs) < 2 || notifs[0]["body"] != tc.first {
				t.Fatalf("want %q ahead of the firing push, got %v", tc.first, notifs)
			}
			if firing := stillFiring(notifs); len(firing) != 0 {
				t.Errorf("the apps count %v as firing\nnotifications: %v", firing, notifs)
			}
		})
	}
}

// Alerts without an alert name share one collapse id but each is its own
// alert, keyed by its fingerprint. One that resolves while another fires in
// the same webhook gets its resolved push or row like any resolve: the other
// one takes nothing of it over. Which push the plugin kept for it does not
// matter: one sent when PushWard refused its Live Activity, or one left
// standing by End or the stale sweep.
func TestAnonymousResolveBesideAnotherFiring(t *testing.T) {
	ctx := context.Background()
	alsoNotify := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	notifyOnly := Config{ActivityMode: ActivityModeLabeled, SeverityLabel: "severity", DefaultSeverity: "warning"}
	anon := func(node, fp, status string) alert {
		a := alert{
			Status:      status,
			Fingerprint: fp,
			Labels:      map[string]string{"instance": node + ":9100"},
			Annotations: map[string]string{"summary": "disk full on " + node},
		}
		if status == alertStatusResolved {
			a.Annotations = map[string]string{"summary": "disk fine on " + node}
		}
		return a
	}
	send := func(b *Bridge, alerts ...alert) { b.handleAlerts(ctx, alerts) }

	for _, tc := range []struct {
		name   string
		cfg    Config
		refuse bool // PushWard refuses every Live Activity
		// untrack makes the plugin stop tracking x while its push stands.
		untrack func(b *Bridge)
	}{
		{"Live Activity refused", alsoNotify, true, nil},
		{"Live Activity ended from the Activities page", alsoNotify, false, func(b *Bridge) {
			b.Forget(ctx, makeSlug("fpX"))
		}},
		{"no Live Activity, stale sweep", notifyOnly, false, func(b *Bridge) {
			b.mu.Lock()
			b.active["fpX"].lastSeen = time.Now().Add(-time.Hour)
			b.mu.Unlock()
			b.sweepStale(ctx, time.Minute)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStubServerFunc(t, func(path string) int {
				if tc.refuse && path == "/activities" {
					return http.StatusUnprocessableEntity
				}
				return http.StatusOK
			})
			b := newTestBridge(t, s.URL, nil, tc.cfg)

			send(b, anon("node-x", "fpX", alertStatusFiring))
			if tc.untrack != nil {
				tc.untrack(b)
			}
			send(b, anon("node-x", "fpX", alertStatusResolved), anon("node-y", "fpY", alertStatusFiring))
			send(b, anon("node-y", "fpY", alertStatusResolved))

			var notifs []map[string]any
			for _, r := range s.notifications() {
				notifs = append(notifs, r.body)
			}
			if firing := stillFiring(notifs); len(firing) != 0 {
				t.Errorf("the apps count %v as firing\nnotifications: %v", firing, notifs)
			}
		})
	}
}

// The Connect page's test push is the firing push of an alert of its own,
// followed at once by its resolved row under the same identity, so the apps
// never count a test as firing, however often it is pressed and whatever
// alert pushes come around it. With Retract on resolve it names no alert, as
// the alert pushes then do not, so it never makes the apps draw the source by
// alert either. Sealed, it is one push without metadata and no row, as a
// sealed alert push, and counts as firing whenever another sender makes the
// apps draw the source by alert: nothing can be filed under its key.
func TestTestNotificationLeavesNoFiringAlert(t *testing.T) {
	ctx := context.Background()
	alsoNotify := Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"}
	sealedCfg := alsoNotify
	sealedCfg.E2EKey = mustKey(t)
	press := func(t *testing.T, b *Bridge) {
		t.Helper()
		sealed, err := b.SendTestNotification(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := b.cfg.E2EKey != nil; sealed != want {
			t.Fatalf("sealed = %v, want %v", sealed, want)
		}
	}
	fire := func(b *Bridge) { b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil) }
	resolve := func(b *Bridge) { b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil) }

	cases := []struct {
		name string
		cfg  Config
		// run gets notifs, which reads what the server holds so far.
		run          func(t *testing.T, b *Bridge, notifs func() []map[string]any)
		pushes, rows int
		// byAlert: the apps end up drawing the source by alert. firing: what
		// they count as firing when they do, here or once another sender's
		// alert push makes them.
		byAlert bool
		firing  []string
	}{
		{"pressed once", alsoNotify, func(t *testing.T, b *Bridge, _ func() []map[string]any) {
			press(t, b)
		}, 1, 1, true, nil},
		{"pressed three times", alsoNotify, func(t *testing.T, b *Bridge, _ func() []map[string]any) {
			press(t, b)
			press(t, b)
			press(t, b)
		}, 3, 3, true, nil},
		{"pressed, then an alert fires and resolves", alsoNotify, func(t *testing.T, b *Bridge, _ func() []map[string]any) {
			press(t, b)
			fire(b)
			resolve(b)
		}, 3, 1, true, nil},
		{"an alert fires, pressed, the alert resolves", alsoNotify, func(t *testing.T, b *Bridge, notifs func() []map[string]any) {
			fire(b)
			press(t, b)
			if firing := stillFiring(notifs()); len(firing) != 1 || firing[0] != "HighCPU/node-1:9100" || !alertMode(notifs()) {
				t.Errorf("while the alert fires the apps count %v as firing, by alert %v; want only the alert", firing, alertMode(notifs()))
			}
			resolve(b)
		}, 3, 1, true, nil},
		// The retracted firing push stays in the apps' history: it would
		// count once another sender draws the source by alert, the test never.
		{"Retract on resolve, pressed around an alert", retractConfig(), func(t *testing.T, b *Bridge, _ func() []map[string]any) {
			press(t, b)
			fire(b)
			press(t, b)
			resolve(b)
			press(t, b)
		}, 4, 3, false, []string{"/node-1:9100"}},
		// Sealed pushes carry no metadata, so each one, a test as much as an
		// alert push, counts once another sender draws the source by alert,
		// until the user deletes it.
		{"sealed, pressed around an alert", sealedCfg, func(t *testing.T, b *Bridge, _ func() []map[string]any) {
			press(t, b)
			fire(b)
			press(t, b)
			resolve(b)
			press(t, b)
		}, 5, 0, false, []string{"unknown-0", "unknown-1", "unknown-2", "unknown-3", "unknown-4"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockServer(t, testutil.MockOptions{})
			b := newTestBridge(t, m.url, nil, tc.cfg)
			notifs := func() []map[string]any {
				n, _ := m.requests(t, http.MethodPost, "/notifications")
				return n
			}

			tc.run(t, b, notifs)

			all := notifs()
			var pushes, rows int
			for _, n := range all {
				if n["push"] == false {
					rows++
				} else {
					pushes++
				}
			}
			if pushes != tc.pushes || rows != tc.rows {
				t.Errorf("got %d pushes and %d inbox-only rows, want %d and %d: %v", pushes, rows, tc.pushes, tc.rows, all)
			}
			if got := alertMode(all); got != tc.byAlert {
				t.Errorf("apps draw the source by alert: %v, want %v", got, tc.byAlert)
			}
			if tc.cfg.E2EKey != nil {
				for _, n := range all {
					if n["metadata"] != nil {
						t.Errorf("sealed push carries metadata %v", n["metadata"])
					}
				}
			}
			if firing := stillFiring(all); strings.Join(firing, ",") != strings.Join(tc.firing, ",") {
				t.Errorf("the apps count %v as firing, want %v\nnotifications: %v", firing, tc.firing, all)
			}
			wantKey := testAlertName + "/" + testFingerprint
			if tc.cfg.RetractOnResolve {
				wantKey = "/" + testFingerprint
			}
			for _, n := range all {
				if n["title"] != testAlertName {
					continue
				}
				if key, _ := appAlertKey(n); key != wantKey {
					t.Errorf("test notification filed under %q, want %q: %v", key, wantKey, n)
				}
				if n["thread_id"] != "grafana" || n["source"] != "grafana" {
					t.Errorf("test notification %v is not under the Grafana source and thread", n)
				}
			}
		})
	}
}

// A retract takes the firing push off the devices, but the apps keep its row,
// read, with its firing body, and no resolved push follows it. With Retract
// on resolve on, no alert push names its alert, so the apps never count one
// as firing; the rest of the metadata still goes.
func TestRetractOnResolvePushesNameNoAlert(t *testing.T) {
	zero := 0
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		opts testutil.MockOptions
		want int // pushes: firing, and resolved when the retract reached no device
	}{
		{"retract reached the devices", testutil.MockOptions{}, 1},
		{"retract reached no device", testutil.MockOptions{RetractDevices: &zero}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockServer(t, tc.opts)
			b := newTestBridge(t, m.url, nil, retractConfig())

			b.handleFiring(ctx, instanceAlert("node-1", "fpA"), nil)
			b.handleResolved(ctx, resolvedInstance("node-1", "fpA"), nil)

			notifs, _ := m.requests(t, http.MethodPost, "/notifications")
			if len(notifs) != tc.want {
				t.Fatalf("got %d pushes, want %d", len(notifs), tc.want)
			}
			for i, n := range notifs {
				md, _ := n["metadata"].(map[string]any)
				if _, ok := md["alertname"]; ok {
					t.Errorf("push %d metadata names the alert: %v", i, md)
				}
				if md["instance"] != "node-1:9100" || md["fingerprint"] != "fpA" || md["severity"] != "critical" {
					t.Errorf("push %d metadata = %v, want the rest of it", i, md)
				}
				if n["title"] != "HighCPU" || n["thread_id"] != "grafana" {
					t.Errorf("push %d = %v, want the title and thread as without retract", i, n)
				}
			}
		})
	}
}
