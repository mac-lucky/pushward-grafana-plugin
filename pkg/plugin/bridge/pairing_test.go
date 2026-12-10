package bridge

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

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
