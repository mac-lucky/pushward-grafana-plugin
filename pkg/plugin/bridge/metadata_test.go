package bridge

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mac-lucky/pushward-integrations/shared/e2e"
	"github.com/mac-lucky/pushward-integrations/shared/pushward"
	"github.com/mac-lucky/pushward-integrations/shared/testutil"
)

const (
	testSilenceURL   = "https://grafana.example.com/alerting/silence/new?alertmanager=grafana&matcher=__alert_rule_uid__%3Dcpu-rule"
	testGeneratorURL = "https://grafana.example.com/alerting/grafana/cpu-rule/view?orgId=1"
	testRunbookURL   = "https://runbooks.example.com/cpu"
)

// cpuAlert is a firing alert with everything a Grafana webhook sends, labels
// the push leaves out included.
func cpuAlert() alert {
	return alert{
		Status: alertStatusFiring,
		Labels: map[string]string{
			"alertname": "HighCPU", "severity": "critical", "instance": "node-1:9100",
			"job": "node", "namespace": "monitoring", "grafana_folder": "Infra", "team": "ops",
		},
		Annotations: map[string]string{
			"summary":     "CPU is at 97%",
			"description": "node-1 has been above 90% for 5m",
			"runbook_url": testRunbookURL,
		},
		Values:       map[string]float64{"A": 1234567, "B": 97.25, "C": 1},
		StartsAt:     "2026-12-10T14:03:07.123456789+01:00",
		Fingerprint:  "a1b2c3d4e5f60718",
		GeneratorURL: testGeneratorURL,
		SilenceURL:   testSilenceURL,
	}
}

// cpuAlertResolved is cpuAlert as Grafana sends its resolve.
func cpuAlertResolved() alert {
	a := cpuAlert()
	a.Status = alertStatusResolved
	a.Annotations = map[string]string{
		"summary":     "CPU back to normal",
		"description": "node-1 has been above 90% for 5m",
		"runbook_url": testRunbookURL,
	}
	a.Values = map[string]float64{"A": 1234567, "B": 41.5, "C": 0}
	return a
}

// node2Resolved is the resolve of HighCPU's second instance, node-2, which
// fired after node-1 and resolves last.
func node2Resolved() alert {
	a := cpuAlertResolved()
	a.Labels = map[string]string{
		"alertname": "HighCPU", "severity": "warning", "instance": "node-2:9100",
		"job": "node", "pod": "exporter-2", "cluster": "eu-1",
	}
	a.Annotations = map[string]string{"summary": "CPU back to normal on node-2"}
	a.Fingerprint = "ffff0000ffff0000"
	return a
}

// The metadata of an alert's push, firing and resolved, as the relay's Grafana
// webhook builds it for the same single alert.
func TestAlertNotificationMetadata(t *testing.T) {
	x512 := strings.Repeat("x", 512)
	overLimit := alert{
		Labels:      map[string]string{"alertname": "DiskFull"},
		Annotations: map[string]string{strings.Repeat("k", 70): "short"},
		StartsAt:    "2026-12-10T13:00:00Z",
		Fingerprint: "fp9",
		// 29 bytes: with its key it is the 20th entry, the last that fits.
		SilenceURL:   "https://grafana.example.com/s",
		GeneratorURL: testGeneratorURL,
		Values:       map[string]float64{"B": 1},
	}
	for i := range 25 {
		overLimit.Annotations[string(rune('a'+i/10))+string(rune('0'+i%10))+"x"] = strings.Repeat("x", 1000)
	}

	cases := []struct {
		name      string
		a         alert
		alertname string
		resolved  bool
		want      map[string]string
	}{
		{
			name: "firing", a: cpuAlert(), alertname: "HighCPU",
			want: map[string]string{
				"alertname":              "HighCPU",
				"severity":               "critical",
				"instance":               "node-1:9100",
				"job":                    "node",
				"namespace":              "monitoring",
				"fingerprint":            "a1b2c3d4e5f60718",
				"annotation_description": "node-1 has been above 90% for 5m",
				"annotation_runbook_url": testRunbookURL,
				"annotation_summary":     "CPU is at 97%",
				"starts_at":              "2026-12-10T13:03:07.123456789Z",
				"silence_url":            testSilenceURL,
				"generator_url":          testGeneratorURL,
				"values":                 "A = 1234567, B = 97.25, C = 1",
			},
		},
		{
			name: "resolved", a: cpuAlertResolved(), alertname: "HighCPU", resolved: true,
			want: map[string]string{
				"alertname":              "HighCPU",
				"severity":               "critical",
				"instance":               "node-1:9100",
				"job":                    "node",
				"namespace":              "monitoring",
				"fingerprint":            "a1b2c3d4e5f60718",
				"annotation_description": "node-1 has been above 90% for 5m",
				"annotation_runbook_url": testRunbookURL,
				"annotation_summary":     "CPU back to normal",
				"starts_at":              "2026-12-10T13:03:07.123456789Z",
				"silence_url":            testSilenceURL,
				"generator_url":          testGeneratorURL,
				"values":                 "A = 1234567, B = 41.5, C = 0",
			},
		},
		{
			// The values fall back to valueString; links that are not http(s)
			// are left out, and so is a start time Grafana did not send.
			name: "without an instance", alertname: "QueueBacklog",
			a: alert{
				Status:       alertStatusFiring,
				Labels:       map[string]string{"alertname": "QueueBacklog", "severity": "warning", "job": "worker"},
				Fingerprint:  "0f0e0d0c",
				ValueString:  "[ var='B' labels={queue=mail} value=1520 ]",
				GeneratorURL: "grafana.example.com/alerting/list",
				SilenceURL:   "javascript:alert(1)",
			},
			want: map[string]string{
				"alertname":   "QueueBacklog",
				"severity":    "warning",
				"job":         "worker",
				"fingerprint": "0f0e0d0c",
				"values":      "[ var='B' labels={queue=mail} value=1520 ]",
			},
		},
		{
			// Values are cut to 512 runes and keys to 64, and 8 KiB of keys
			// and values stop the annotations after 15. Shorter entries
			// after them still fit, up to 20 entries.
			name: "over the limits", a: overLimit, alertname: "DiskFull",
			want: func() map[string]string {
				m := map[string]string{
					"alertname":                             "DiskFull",
					"fingerprint":                           "fp9",
					"annotation_" + strings.Repeat("k", 53): "short",
					"starts_at":                             "2026-12-10T13:00:00Z",
					"silence_url":                           "https://grafana.example.com/s",
				}
				for _, k := range []string{"a0x", "a1x", "a2x", "a3x", "a4x", "a5x", "a6x", "a7x", "a8x", "a9x", "b0x", "b1x", "b2x", "b3x", "b4x"} {
					m["annotation_"+k] = x512
				}
				return m
			}(),
		},
		{
			// Cut by runes, never inside one; the byte budget counts the
			// UTF-8 bytes.
			name: "non-ASCII label values", alertname: "Dysk pe\u0142ny",
			a: alert{
				Labels: map[string]string{"alertname": "Dysk pe\u0142ny", "instance": "w\u0119ze\u0142-1", "cluster": "\u6771\u4eac"},
				Annotations: map[string]string{
					"summary":      "\u0141adowanie 98% \u00b7 w\u0119ze\u0142-1",
					"description":  strings.Repeat("\u017c", 600),
					"\u8aac\u660e": "\u30c7\u30a3\u30b9\u30af\u304c\u3044\u3063\u3071\u3044",
				},
				Fingerprint: "fpUTF8",
			},
			want: map[string]string{
				"alertname":               "Dysk pe\u0142ny",
				"instance":                "w\u0119ze\u0142-1",
				"cluster":                 "\u6771\u4eac",
				"fingerprint":             "fpUTF8",
				"annotation_description":  strings.Repeat("\u017c", 512),
				"annotation_summary":      "\u0141adowanie 98% \u00b7 w\u0119ze\u0142-1",
				"annotation_\u8aac\u660e": "\u30c7\u30a3\u30b9\u30af\u304c\u3044\u3063\u3071\u3044",
			},
		},
		{
			// The title falls back to "Grafana Alert", the metadata names no
			// alert, as the relay's.
			name: "anonymous alert", alertname: "Grafana Alert",
			a:    alert{Labels: map[string]string{"instance": "node-2"}, Fingerprint: "fp0"},
			want: map[string]string{"instance": "node-2", "fingerprint": "fp0"},
		},
		{
			// The firing push went out for node-1. node-2 resolving last
			// keeps its own severity, cluster, annotations and values, and
			// takes node-1's instance labels and fingerprint, so the apps
			// end the alert node-1's push started. node-1 had no pod label,
			// so node-2's is left out too.
			name: "resolved by another instance than the one that fired", alertname: "HighCPU", resolved: true,
			a: node2Resolved().withIdentity(identityOf(cpuAlert())),
			want: map[string]string{
				"alertname":          "HighCPU",
				"severity":           "warning",
				"instance":           "node-1:9100",
				"job":                "node",
				"namespace":          "monitoring",
				"cluster":            "eu-1",
				"fingerprint":        "a1b2c3d4e5f60718",
				"annotation_summary": "CPU back to normal on node-2",
				"starts_at":          "2026-12-10T13:03:07.123456789Z",
				"silence_url":        testSilenceURL,
				"generator_url":      testGeneratorURL,
				"values":             "A = 1234567, B = 41.5, C = 0",
			},
		},
		{
			// The firing push named no instance label: neither does the
			// resolve, or the apps would file it under node-2 instead of
			// the fingerprint the firing push went by.
			name: "resolved, the firing push had no instance label", alertname: "QueueBacklog", resolved: true,
			a: alert{
				Status:      alertStatusResolved,
				Labels:      map[string]string{"alertname": "QueueBacklog", "instance": "node-2"},
				Fingerprint: "0f0e0d0d",
			}.withIdentity(identityOf(alert{Labels: map[string]string{"alertname": "QueueBacklog"}, Fingerprint: "0f0e0d0c"})),
			want: map[string]string{"alertname": "QueueBacklog", "fingerprint": "0f0e0d0c"},
		},
		{
			name: "backstop resolve, the name and the firing push's identity", alertname: "HighCPU", resolved: true,
			a: namedAlert("HighCPU", identityOf(cpuAlert())),
			want: map[string]string{
				"alertname":   "HighCPU",
				"instance":    "node-1:9100",
				"job":         "node",
				"namespace":   "monitoring",
				"fingerprint": "a1b2c3d4e5f60718",
			},
		},
		{
			name: "backstop resolve, firing push not known", alertname: "HighCPU", resolved: true,
			a:    namedAlert("HighCPU", nil),
			want: map[string]string{"alertname": "HighCPU"},
		},
		{
			name: "nothing to carry", alertname: "Grafana Alert",
			a:    alert{},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildAlertNotification(tc.a, "", tc.alertname, tc.resolved, pushward.LevelActive).Metadata
			if !maps.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
				t.Errorf("metadata mismatch\n got: %v\nwant: %v", got, tc.want)
			}
			if len(got) > maxMetaEntries {
				t.Errorf("%d entries, want at most %d", len(got), maxMetaEntries)
			}
			size := 0
			for k, v := range got {
				size += len(k) + len(v)
				if utf8.RuneCountInString(k) > maxMetaKeyRunes || utf8.RuneCountInString(v) > maxMetaValueRunes || !utf8.ValidString(v) {
					t.Errorf("entry %q = %q is over a cap or cut inside a rune", k, v)
				}
			}
			if size > maxMetaBytes {
				t.Errorf("metadata is %d bytes, want at most %d", size, maxMetaBytes)
			}
		})
	}
}

// Metadata is the one field the push gains; the body changes only for a
// resolve without a summary. The rest is what decides how banners stack and
// replace on the devices. The firing push's identity changes only the
// resolved push's metadata, never its subtitle or body.
func TestAlertNotificationFieldsUnchanged(t *testing.T) {
	const slug = "grafana-0011223344556677"
	base := pushward.SendNotificationRequest{
		Title:        "HighCPU",
		Subtitle:     "Grafana · node-1:9100",
		ThreadID:     "grafana",
		CollapseID:   "grafana-dfdea4ba0b4c",
		Source:       "grafana",
		Level:        pushward.LevelCritical,
		Push:         pushward.BoolPtr(true),
		ActivitySlug: slug,
	}
	firing := base
	firing.Body = "CPU is at 97%"
	resolved := base
	resolved.Body = "Resolved · CPU back to normal"
	otherInstance := base
	otherInstance.Subtitle = "Grafana · node-2:9100"
	otherInstance.Body = "Resolved · CPU back to normal on node-2"
	noSummary := base
	noSummary.Subtitle = "Grafana"
	noSummary.Body = "Resolved · HighCPU"

	for _, tc := range []struct {
		name     string
		a        alert
		resolved bool
		want     pushward.SendNotificationRequest
	}{
		{"firing", cpuAlert(), false, firing},
		{"resolved", cpuAlertResolved(), true, resolved},
		{"resolved by another instance", node2Resolved().withIdentity(identityOf(cpuAlert())), true, otherInstance},
		{"resolved without a summary", namedAlert("HighCPU", identityOf(cpuAlert())), true, noSummary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := buildAlertNotification(tc.a, slug, "HighCPU", tc.resolved, pushward.LevelCritical)
			if got.Metadata["alertname"] != "HighCPU" {
				t.Errorf("metadata = %v, want the alert name in it", got.Metadata)
			}
			got.Metadata = nil
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("request changed\n got: %+v\nwant: %+v", got, tc.want)
			}
		})
	}
}

// The webhook's own field names reach the metadata: silenceURL, and
// valueString when there are no values.
func TestWebhookAlertMetadataFields(t *testing.T) {
	raw := `{"status":"firing","alerts":[{
		"status":"firing",
		"labels":{"alertname":"HighCPU","instance":"node-1:9100"},
		"annotations":{"summary":"CPU is at 97%"},
		"startsAt":"2026-12-10T13:03:07Z",
		"fingerprint":"a1b2c3d4e5f60718",
		"generatorURL":"` + testGeneratorURL + `",
		"silenceURL":"` + testSilenceURL + `",
		"dashboardURL":"https://grafana.example.com/d/abc",
		"valueString":"[ var='B' labels={} value=97 ]"
	}]}`
	var p webhookPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	got := alertMetadata(p.Alerts[0])
	want := map[string]string{
		"alertname":          "HighCPU",
		"instance":           "node-1:9100",
		"fingerprint":        "a1b2c3d4e5f60718",
		"annotation_summary": "CPU is at 97%",
		"starts_at":          "2026-12-10T13:03:07Z",
		"silence_url":        testSilenceURL,
		"generator_url":      testGeneratorURL,
		"values":             "[ var='B' labels={} value=97 ]",
	}
	if !maps.Equal(got, want) {
		t.Errorf("metadata mismatch\n got: %v\nwant: %v", got, want)
	}
}

// What the client puts on the wire: the metadata, under "metadata".
func TestAlertPushSendsMetadata(t *testing.T) {
	s := newStubServer(t)
	b := newTestBridge(t, s.URL, nil, Config{AlsoNotify: true, SeverityLabel: "severity", DefaultSeverity: "warning"})

	b.handleFiring(context.Background(), cpuAlert(), nil)

	notif := s.find(http.MethodPost, "/notifications")
	if notif == nil {
		t.Fatal("expected a POST /notifications")
	}
	got, _ := notif.body["metadata"].(map[string]any)
	want := alertMetadata(cpuAlert())
	if len(got) != len(want) {
		t.Fatalf("metadata = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("metadata[%q] = %v, want %q", k, got[k], v)
		}
	}
}

// A sealed push and a content-free one carry no metadata: every entry would
// repeat what the envelope hides. The envelope itself is unchanged.
func TestSealedAlertPushCarriesNoMetadata(t *testing.T) {
	secrets := []string{
		"HighCPU", "node-1", "CPU is", "CPU back", "monitoring", "critical",
		"a1b2c3d4e5f60718", "grafana.example.com", "runbooks.example.com", "97.25", "41.5", "2026-12-10",
	}
	for _, tc := range []struct {
		name     string
		a        alert
		resolved bool
		wantBody string
	}{
		{"firing", cpuAlert(), false, "CPU is at 97%"},
		{"resolved", cpuAlertResolved(), true, "Resolved · CPU back to normal"},
	} {
		a, resolved, wantBody := tc.a, tc.resolved, tc.wantBody
		t.Run(tc.name, func(t *testing.T) {
			m := newMockServer(t, testutil.MockOptions{})
			cfg := ackConfig()
			cfg.E2EKey = mustKey(t)
			b := newTestBridge(t, m.url, nil, cfg)
			slug := makeSlug("HighCPU")

			b.sendAlertNotification(context.Background(), slog.Default(), a, slug, slug, "HighCPU", resolved, b.ackEnabled())

			notifs, _ := m.requests(t, http.MethodPost, "/notifications")
			if len(notifs) != 1 {
				t.Fatalf("got %d notifications, want 1", len(notifs))
			}
			if md, ok := notifs[0]["metadata"]; ok {
				t.Errorf("sealed push carries metadata %v", md)
			}
			raw := m.rawNotifications(t)[0]
			for _, s := range secrets {
				if strings.Contains(raw, s) {
					t.Errorf("sealed request contains %q: %s", s, raw)
				}
			}
			env, _ := notifs[0]["encrypted"].(string)
			msg, err := e2e.Open(mustKey(t), env)
			if err != nil {
				t.Fatalf("open envelope: %v", err)
			}
			if msg.Title != "HighCPU" || msg.Subtitle != "Grafana · node-1:9100" || msg.Body != wantBody {
				t.Errorf("opened %+v, want the alert text", msg)
			}
			if notifs[0]["thread_id"] != "grafana" || notifs[0]["collapse_id"] != "grafana-dfdea4ba0b4c" {
				t.Errorf("sealed push lost its thread or collapse id: %v", notifs[0])
			}
		})
	}

	t.Run("content-free", func(t *testing.T) {
		m := newMockServer(t, testutil.MockOptions{})
		cfg := ackConfig()
		cfg.E2EKeyError = "an encryption key is 64 hex characters, got 12"
		b := newTestBridge(t, m.url, nil, cfg)
		slug := makeSlug("HighCPU")

		b.sendAlertNotification(context.Background(), slog.Default(), cpuAlert(), slug, slug, "HighCPU", false, b.ackEnabled())

		notifs, _ := m.requests(t, http.MethodPost, "/notifications")
		if len(notifs) != 1 {
			t.Fatalf("got %d notifications, want 1", len(notifs))
		}
		if md, ok := notifs[0]["metadata"]; ok {
			t.Errorf("content-free push carries metadata %v", md)
		}
		raw := m.rawNotifications(t)[0]
		for _, s := range secrets {
			if strings.Contains(raw, s) {
				t.Errorf("content-free request contains %q: %s", s, raw)
			}
		}
	})
}

func TestSealNotificationMetadata(t *testing.T) {
	newReq := func() pushward.SendNotificationRequest {
		return buildAlertNotification(cpuAlert(), "", "HighCPU", false, pushward.LevelActive)
	}

	req := newReq()
	if sealed, err := SealNotification(nil, "", &req); sealed || err != nil || !maps.Equal(req.Metadata, alertMetadata(cpuAlert())) {
		t.Errorf("no key: sealed=%v err=%v metadata=%v, want the push as it was", sealed, err, req.Metadata)
	}

	req = newReq()
	if sealed, err := SealNotification(mustKey(t), "", &req); !sealed || err != nil || req.Metadata != nil {
		t.Errorf("key: sealed=%v err=%v metadata=%v, want sealed without metadata", sealed, err, req.Metadata)
	}

	// An unusable key leaves req to the caller, which sends it content-free.
	req = newReq()
	if sealed, err := SealNotification(nil, "bad key", &req); sealed || err == nil || req.Metadata == nil {
		t.Errorf("bad key: sealed=%v err=%v metadata=%v, want an error and req unchanged", sealed, err, req.Metadata)
	}
	contentFree(&req, false, contentFreeBody)
	if req.Metadata != nil {
		t.Errorf("content-free metadata = %v, want none", req.Metadata)
	}
}
