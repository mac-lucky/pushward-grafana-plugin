package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mac-lucky/pushward-integrations/shared/pushward"
	"github.com/mac-lucky/pushward-integrations/shared/testutil"
)

// firingOnMock puts HighCPU's timeline on the mock the way the instance before
// a settings save left it: created and showing a firing value.
func firingOnMock(t *testing.T, b *Bridge) {
	t.Helper()
	ctx := context.Background()
	slug := makeSlug("HighCPU")
	if err := b.pwClient.CreateActivity(ctx, slug, "HighCPU", 5, 0, 0); err != nil {
		t.Fatal(err)
	}
	content := b.buildContent(firingAlert(), "critical", map[string]float64{"HighCPU": 97})
	if err := b.pwClient.UpdateActivity(ctx, slug, pushward.UpdateRequest{State: pushward.StateOngoing, Content: content}); err != nil {
		t.Fatal(err)
	}
}

// endedPatches returns the ENDED updates sent to HighCPU's activity.
func endedPatches(t *testing.T, m mockServer) []map[string]any {
	t.Helper()
	patches, _ := m.requests(t, http.MethodPatch, "/activities/"+makeSlug("HighCPU"))
	var out []map[string]any
	for _, p := range patches {
		if p["state"] == pushward.StateEnded {
			out = append(out, p)
		}
	}
	return out
}

// A resolve the instance does not track, as after a settings save, still ends
// the Live Activity the previous instance left firing, and sends the resolved
// push when AlsoNotify asks for one and retract does not take it back instead.
func TestUntrackedResolveEndsActivity(t *testing.T) {
	slug := makeSlug("HighCPU")
	cases := []struct {
		name       string
		cfg        Config
		wantPush   bool
		wantQueued int
	}{
		{"also notify off", Config{SeverityLabel: "severity", DefaultSeverity: "warning"}, false, 0},
		{"also notify on", ackConfig(), true, 0},
		{"also notify with retract on resolve", retractConfig(), false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockServer(t, testutil.MockOptions{})
			b := newTestBridge(t, m.url, nil, tc.cfg)
			firingOnMock(t, b)

			b.handleResolved(context.Background(), resolvedAlert(), nil)

			ended := endedPatches(t, m)
			if len(ended) != 1 {
				t.Fatalf("got %d ENDED updates, want 1", len(ended))
			}
			content, _ := ended[0]["content"].(map[string]any)
			if content["icon"] != resolvedIcon || content["accent_color"] != pushward.ColorGreen {
				t.Errorf("ENDED content icon/color = %v/%v, want %s/%s", content["icon"], content["accent_color"], resolvedIcon, pushward.ColorGreen)
			}
			if _, ok := content["value"]; ok {
				t.Errorf("ENDED content carries value %v, want none so the stored series survive", content["value"])
			}
			if content["state"] != "CPU back to normal" {
				t.Errorf("ENDED content state = %v, want the resolve's summary", content["state"])
			}

			notifs, _ := m.requests(t, http.MethodPost, "/notifications")
			if !tc.wantPush {
				if len(notifs) != 0 {
					t.Errorf("got %d notifications, want none", len(notifs))
				}
			} else {
				if len(notifs) != 1 {
					t.Fatalf("got %d notifications, want the resolved push", len(notifs))
				}
				if body, _ := notifs[0]["body"].(string); !strings.HasPrefix(body, "Resolved") {
					t.Errorf("push body = %q, want the resolved push", body)
				}
				if notifs[0]["activity_slug"] != slug {
					t.Errorf("push activity_slug = %v, want %s (the end went through)", notifs[0]["activity_slug"], slug)
				}
			}
			if got := len(b.retracts); got != tc.wantQueued {
				t.Errorf("%d retracts queued, want %d", got, tc.wantQueued)
			}
		})
	}
}

// No activity on the server (never created, or already gone) is not an error:
// the resolved push still goes out, without a link to the missing activity.
func TestUntrackedResolveActivityGone(t *testing.T) {
	m := newMockServer(t, testutil.MockOptions{})
	b := newTestBridge(t, m.url, nil, ackConfig())
	dl := &recLog{}
	b.deliveryLog = dl

	b.handleResolved(context.Background(), resolvedAlert(), nil)

	if patches, _ := m.requests(t, http.MethodPatch, "/activities/"+makeSlug("HighCPU")); len(patches) != 1 {
		t.Fatalf("got %d PATCH requests, want the one ENDED attempt", len(patches))
	}
	if e := dl.find("resolved"); e != nil {
		t.Errorf("delivery log has %+v for an activity that does not exist, want nothing", e)
	}
	notifs, _ := m.requests(t, http.MethodPost, "/notifications")
	if len(notifs) != 1 {
		t.Fatalf("got %d notifications, want the resolved push", len(notifs))
	}
	if s, _ := notifs[0]["activity_slug"].(string); s != "" {
		t.Errorf("push activity_slug = %q, want none for a missing activity", s)
	}
}

// What an untracked resolve leaves alone: an alert name that fires again in
// the same payload, and an alert this instance ended already (the backstop,
// End, an earlier resolve). The push an alert ended from the Activities page
// left standing still gets its resolved row, in the inbox only: End told the
// user nothing about the alert, but its resolve is no news either.
func TestUntrackedResolveSkips(t *testing.T) {
	notifyOnly := func() alert {
		a := resolvedAlert()
		a.Labels[LabelActivity] = "false"
		return a
	}
	cases := []struct {
		name      string
		before    func(t *testing.T, b *Bridge)
		a         alert
		noRetract map[string]bool
		wantEnded int
		wantPush  int
		wantRows  int // inbox-only notifications
	}{
		{"fires again in the same payload", nil, resolvedAlert(),
			map[string]bool{alertCollapseID("HighCPU"): true}, 0, 0, 0},
		{"no Live Activity, fires again in the same payload", nil, notifyOnly(),
			map[string]bool{alertCollapseID("HighCPU"): true}, 0, 0, 0},
		{"ended by the alertmanager backstop", func(t *testing.T, b *Bridge) {
			b.grafanaClient = resolvingResolver{}
			b.active["HighCPU"] = trackedHighCPU("fp1")
			b.checkAlertStates(context.Background())
		}, resolvedAlert(), nil, 1, 1, 0},
		{"no Live Activity, ended by the alertmanager backstop", func(t *testing.T, b *Bridge) {
			b.grafanaClient = resolvingResolver{}
			st := trackedHighCPU("fp1")
			st.notifyOnly = true
			b.active["HighCPU"] = st
			b.checkAlertStates(context.Background())
		}, notifyOnly(), nil, 0, 1, 0},
		{"ended from the Activities page", func(t *testing.T, b *Bridge) {
			b.active["HighCPU"] = trackedHighCPU("fp1")
			b.Forget(context.Background(), makeSlug("HighCPU"))
		}, resolvedAlert(), nil, 0, 0, 1},
		{"ended by an earlier untracked resolve", func(t *testing.T, b *Bridge) {
			b.handleResolved(context.Background(), resolvedAlert(), nil)
		}, resolvedAlert(), nil, 1, 1, 0},
		{"no Live Activity, ended by an earlier untracked resolve", func(t *testing.T, b *Bridge) {
			b.handleResolved(context.Background(), notifyOnly(), nil)
		}, notifyOnly(), nil, 0, 1, 0},
		{"ended by the resolve of a tracked alert", func(t *testing.T, b *Bridge) {
			b.active["HighCPU"] = trackedHighCPU("fp1")
			b.handleResolved(context.Background(), resolvedAlert(), nil)
		}, resolvedAlert(), nil, 1, 1, 0},
		{"no Live Activity, ended by the resolve of a tracked alert", func(t *testing.T, b *Bridge) {
			st := trackedHighCPU("fp1")
			st.notifyOnly = true
			b.active["HighCPU"] = st
			b.handleResolved(context.Background(), notifyOnly(), nil)
		}, notifyOnly(), nil, 0, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockServer(t, testutil.MockOptions{})
			cfg := ackConfig()
			cfg.Ack = false // no receipts to cancel; only ends and pushes count
			b := newTestBridge(t, m.url, nil, cfg)
			firingOnMock(t, b)
			if tc.before != nil {
				tc.before(t, b)
			}

			w := &webhook{noRetract: tc.noRetract}
			b.handleResolved(context.Background(), tc.a, w)
			b.sendRows(context.Background(), w)

			if got := len(endedPatches(t, m)); got != tc.wantEnded {
				t.Errorf("got %d ENDED updates, want %d", got, tc.wantEnded)
			}
			notifs, _ := m.requests(t, http.MethodPost, "/notifications")
			var pushes, rows int
			for _, n := range notifs {
				if n["push"] == false {
					rows++
				} else {
					pushes++
				}
			}
			if pushes != tc.wantPush || rows != tc.wantRows {
				t.Errorf("got %d pushes and %d inbox-only rows, want %d and %d", pushes, rows, tc.wantPush, tc.wantRows)
			}
		})
	}
}

// An alert without a Live Activity that resolves untracked, as after a
// settings save, still gets its resolved push: no ENDED update, since there
// is no activity, and none with Retract on resolve, which takes the firing
// push back instead.
func TestUntrackedResolveNotifyOnly(t *testing.T) {
	resolved := resolvedAlert()
	resolved.Labels[LabelActivity] = "false"
	cases := []struct {
		name       string
		cfg        Config
		wantPush   bool
		wantQueued int
	}{
		{"push", Config{SeverityLabel: "severity", DefaultSeverity: "warning"}, true, 0},
		{"push with acknowledge", ackConfig(), true, 0},
		{"retract on resolve", retractConfig(), false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockServer(t, testutil.MockOptions{})
			b := newTestBridge(t, m.url, nil, tc.cfg)

			b.handleResolved(context.Background(), resolved, nil)

			if patches, _ := m.requests(t, http.MethodPatch, "/activities/"+makeSlug("HighCPU")); len(patches) != 0 {
				t.Errorf("got %d activity updates for an alert without one", len(patches))
			}
			notifs, _ := m.requests(t, http.MethodPost, "/notifications")
			if !tc.wantPush {
				if len(notifs) != 0 {
					t.Errorf("got %d notifications, want none", len(notifs))
				}
			} else {
				if len(notifs) != 1 {
					t.Fatalf("got %d notifications, want the resolved push", len(notifs))
				}
				n := notifs[0]
				if n["body"] != "Resolved · CPU back to normal" || n["push"] != true {
					t.Errorf("push = %v, want the resolved push", n)
				}
				if s, _ := n["activity_slug"].(string); s != "" {
					t.Errorf("push activity_slug = %q, want none", s)
				}
				md, _ := n["metadata"].(map[string]any)
				if md["alertname"] != "HighCPU" || md["fingerprint"] != "fp1" {
					t.Errorf("push metadata = %v, want the alert's", md)
				}
			}
			if got := len(b.retracts); got != tc.wantQueued {
				t.Errorf("%d retracts queued, want %d", got, tc.wantQueued)
			}
		})
	}
}

// The resolve of an alert fired again after its untracked end ends it again:
// the firing alert took the slug back.
func TestUntrackedResolveAfterRefire(t *testing.T) {
	m := newMockServer(t, testutil.MockOptions{})
	b := newTestBridge(t, m.url, nil, Config{SeverityLabel: "severity", DefaultSeverity: "warning"})
	firingOnMock(t, b)

	b.handleResolved(context.Background(), resolvedAlert(), nil)
	again := firingAlert()
	again.Values = map[string]float64{"A": 97}
	b.handleFiring(context.Background(), again, nil)
	b.mu.Lock()
	delete(b.active, "HighCPU") // a settings save again
	b.mu.Unlock()
	b.handleResolved(context.Background(), resolvedAlert(), nil)

	if got := len(endedPatches(t, m)); got != 2 {
		t.Errorf("got %d ENDED updates, want one per resolve", got)
	}
}

// A refused end: a 422 (an activity whose first timeline update never landed
// has no values to keep) falls back to a bare ENDED state, and every refusal
// but a 404 lands in the delivery log as a failure.
func TestUntrackedResolveRefusedEnd(t *testing.T) {
	slug := makeSlug("HighCPU")
	cases := []struct {
		name                   string
		contentCode, stateCode int // answers to the ENDED update with content, and to the bare state
		wantPatches            int
		wantOK                 bool
	}{
		{"no values yet", http.StatusUnprocessableEntity, http.StatusOK, 2, true},
		{"bare state refused too", http.StatusUnprocessableEntity, http.StatusForbidden, 2, false},
		{"key rejected", http.StatusUnauthorized, http.StatusOK, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				patches []map[string]any
				notifs  []map[string]any
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				code := http.StatusOK
				mu.Lock()
				switch r.Method {
				case http.MethodPatch:
					patches = append(patches, body)
					code = tc.stateCode
					if _, ok := body["content"]; ok {
						code = tc.contentCode
					}
				case http.MethodPost:
					notifs = append(notifs, body)
				}
				mu.Unlock()
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)
			b := newTestBridge(t, srv.URL, nil, Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"})
			dl := &recLog{}
			b.deliveryLog = dl

			b.handleResolved(context.Background(), resolvedAlert(), nil)

			mu.Lock()
			defer mu.Unlock()
			if len(patches) != tc.wantPatches {
				t.Fatalf("got %d PATCH requests, want %d", len(patches), tc.wantPatches)
			}
			if last := patches[len(patches)-1]; last["state"] != pushward.StateEnded {
				t.Errorf("last PATCH %v, want state ENDED", last)
			}
			e := dl.find("resolved")
			if e == nil || e.ok != tc.wantOK {
				t.Fatalf("delivery log entry %+v, want ok=%v", e, tc.wantOK)
			}
			if len(notifs) != 1 {
				t.Fatalf("got %d notifications, want the resolved push", len(notifs))
			}
			wantLink := ""
			if tc.wantOK {
				wantLink = slug
			}
			if s, _ := notifs[0]["activity_slug"].(string); s != wantLink {
				t.Errorf("push activity_slug = %q, want %q", s, wantLink)
			}
		})
	}
}
