package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/mac-lucky/pushward-integrations/shared/pushward"

	"github.com/mac-lucky/pushward-grafana-plugin/pkg/plugin/bridge"
)

// webhookResourcePath is the in-Grafana path the Connect wizard points the
// auto-created webhook contact point at (the frontend prepends the origin).
const webhookResourcePath = "/api/plugins/pushward-alerts-app/resources/webhook"

var (
	errGrafanaURLUnavailable = errors.New("grafana app URL unavailable (no request context yet)")
	errNoDatasource          = errors.New("no datasource configured for timeline history")
	errNoGrafanaToken        = errors.New("no Grafana service-account token for datasource history: run the Connect wizard (or enable the externalServiceAccounts feature toggle)")
)

// webhookSAName is the service account the Connect wizard creates for the
// contact point (WEBHOOK_SA_NAME in src/api.ts).
const webhookSAName = "pushward-alerts-webhook"

// access says who may call a resource route.
type access int

const (
	accessEditor  access = iota // an org Editor or Admin
	accessViewer                // anyone signed in to the org
	accessAdmin                 // an org Admin
	accessWebhook               // the webhook service account
)

// registerRoutes wires the plugin's resource endpoints. Paths are relative to
// /api/plugins/pushward-alerts-app/resources. Each route names who may call
// it, checked on the handler the mux picked, so no spelling of a path can
// reach a handler past its check.
func (a *App) registerRoutes(mux *http.ServeMux) {
	route := func(path string, need access, h http.HandlerFunc) {
		mux.HandleFunc(path, a.authorize(need, h))
	}
	// Status only, no secret: what the Overview and Connect pages show.
	route("/healthz", accessViewer, a.handleHealthz)
	route("/config", accessViewer, a.handleConfig)
	route("/test", accessAdmin, a.handleTest)
	route("/webhook", accessWebhook, a.handleWebhook)
	route("/activities", accessEditor, a.handleActivities)
	route("/activities/end", accessAdmin, a.handleEndActivity)
	route("/active", accessEditor, a.handleActive)
	route("/widgets", accessEditor, a.handleWidgets)
	route("/history", accessEditor, a.handleHistory)
	route("/stats", accessViewer, a.handleStats)
}

// authorize answers 403 unless the Grafana caller of the request has need.
func (a *App) authorize(need access, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if msg := a.denied(backend.PluginConfigFromContext(r.Context()), need); msg != "" {
			if need == accessWebhook {
				// Grafana shows the contact point failing; this says why.
				slog.Warn("refused a webhook call", "reason", msg)
			}
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "message": msg})
			return
		}
		h(w, r)
	}
}

// denied returns why the caller in pc may not call a route needing need, or
// "" when it may. Grafana passes only the org role: a Grafana server admin who
// is not an Admin of the org counts by that org role. Anonymous access has no
// login and is refused everywhere.
func (a *App) denied(pc backend.PluginContext, need access) string {
	u := pc.User
	if u == nil || u.Login == "" {
		return "Sign in to Grafana to use PushWard."
	}
	switch need {
	case accessWebhook:
		// Grafana 11 and later name every service account sa-<org id>-<name>
		// (a migration renamed the older sa-<name> ones), and a login is
		// unique, so once the account exists no user can take its login.
		// Without the Connect wizard's token there may be no such account.
		// OrgID over Namespace: Grafana 12 fills OrgID from the caller.
		// An org Admin may name more logins in jsonData.webhookLogins, for a
		// contact point set up by hand with another service account.
		if slices.Contains(a.settings.WebhookLogins, u.Login) {
			return ""
		}
		if a.settings.WebhookToken == "" {
			return "PushWard has no webhook token yet. Run the Connect wizard, or provision secureJsonData.webhookToken with the token of the " + webhookSAName + " service account."
		}
		if u.Login != fmt.Sprintf("sa-%d-%s", pc.OrgID, webhookSAName) { //nolint:staticcheck
			return "Only the PushWard contact point may post alerts here, with the token of the " + webhookSAName + " service account, or a login listed in jsonData.webhookLogins. Run the Connect wizard to set it up."
		}
	case accessViewer: // a login is all it takes
	case accessAdmin:
		if u.Role != "Admin" {
			return "This needs the Admin role in this Grafana organization."
		}
	default:
		if u.Role != "Admin" && u.Role != "Editor" {
			return "PushWard needs the Editor role or higher in this Grafana organization."
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// requireGet rejects any verb other than GET on a read endpoint, mirroring the
// explicit POST guards on handleTest/handleWebhook. Returns true when the
// request may proceed.
func requireGet(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"message": "method not allowed"})
		return false
	}
	return true
}

// listEnvelope is the server's list response shape. NextCursor is empty on the
// final (or only) page; /widgets is unpaginated and never sets it.
type listEnvelope struct {
	Items      []json.RawMessage `json:"items"`
	NextCursor string            `json:"next_cursor"`
}

// handleHealthz is the status probe for the UI. It validates the key against
// api.pushward.app (GET /auth/me), mirroring CheckHealth so the badges and the
// plugin health page agree. apiKey is the confirmed-valid flag; apiKeyStatus is
// the precise tri-state ("valid"/"rejected"/"unknown") so the UI can tell a
// rejected key from a transient reachability blip.
func (a *App) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if !requireGet(w, r) {
		return
	}
	status, detail := a.probeAPIKeyCached(r.Context())
	keyValid := status == probeValid
	dsOK := a.settings.DatasourceUID != ""
	historyOK := dsOK && a.historyTokenAvailable()
	widgetsPublishing, widgetsMsg := a.widgetStatus()

	statusStr := "unknown"
	switch status {
	case probeValid:
		statusStr = "valid"
	case probeRejected:
		statusStr = "rejected"
	}

	msg := "ok"
	switch {
	case status != probeValid:
		msg = detail
	case !dsOK:
		msg = "No datasource selected (timeline history disabled)"
	case !historyOK:
		msg = "Datasource selected, but timeline history is disabled — run the Connect wizard to authorize datasource queries"
	}
	// Benign widget setup states (no datasource/key yet, engine starting) ride in
	// the message text; only a genuine parse/validate failure populates the
	// dedicated widgetsError field that the UI renders as a configuration error.
	// An invalid encryption key rides only in e2eError, the same way.
	if a.settings.WidgetsError == "" && widgetsMsg != "" {
		msg += " | Widgets: " + widgetsMsg
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           keyValid,
		"apiKey":       keyValid,
		"apiKeyStatus": statusStr,
		"datasource":   dsOK,
		"history":      historyOK,
		"widgets":      widgetsPublishing,
		"widgetsError": a.settings.WidgetsError,
		"e2eError":     a.settings.E2EError,
		"message":      msg,
	})
}

// handleConfig echoes the non-secret configuration plus connection status. It
// never returns the API key, webhook token or encryption key; the encryption
// key shows only as its Key ID, which the apps display next to the key.
func (a *App) handleConfig(w http.ResponseWriter, r *http.Request) {
	if !requireGet(w, r) {
		return
	}
	s := a.settings
	e2eKeyID := ""
	if s.E2EKey != nil {
		e2eKeyID = s.E2EKey.KID()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"apiUrl":           s.APIURL,
		"datasourceUid":    s.DatasourceUID,
		"severityLabel":    s.SeverityLabel,
		"defaultSeverity":  s.DefaultSeverity,
		"priority":         s.Priority,
		"activityMode":     s.ActivityMode,
		"historyWindow":    s.HistoryWindow.String(),
		"pollInterval":     s.PollInterval.String(),
		"cleanupDelay":     s.CleanupDelay.String(),
		"staleTimeout":     s.StaleTimeout.String(),
		"smoothing":        s.Smoothing,
		"scale":            s.Scale,
		"decimals":         s.Decimals,
		"widgetCount":      len(s.Widgets),
		"widgetsError":     s.WidgetsError,
		"apiKeySet":        s.APIKey != "",
		"webhookConnected": s.WebhookToken != "",
		"webhookUrl":       webhookResourcePath,
		"e2eKeyId":         e2eKeyID,
		"e2eError":         s.E2EError,
	})
}

// endActivityRequest is the body for POST /activities/end.
type endActivityRequest struct {
	Slug string `json:"slug"`
}

// handleEndActivity ends a running Live Activity on the user's behalf. It first
// tells the bridge to forget the slug (so the poller / alertmanager backstop
// won't resurrect an alert-driven activity), then sends a terminal ENDED state
// to PushWard. Ending via state=ended uses the hlk_ key's activity:update scope
// already required by the bridge - no extra scope needed.
func (a *App) handleEndActivity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "message": "method not allowed"})
		return
	}
	if a.settings.APIKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "PushWard API key not set"})
		return
	}
	var body endActivityRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || strings.TrimSpace(body.Slug) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "slug required"})
		return
	}

	if a.bridge != nil {
		a.bridge.Forget(r.Context(), body.Slug)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := a.pw.PatchActivity(ctx, body.Slug, pushward.PatchRequest{State: pushward.StateEnded}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleActive returns the bridge's currently tracked alerts so the Activities
// page can map an activity slug to the alert identity (rule UID / alertname) it
// needs to build silence matchers.
func (a *App) handleActive(w http.ResponseWriter, r *http.Request) {
	if !requireGet(w, r) {
		return
	}
	var active []bridge.ActiveAlert
	if a.bridge != nil {
		active = a.bridge.ActiveAlerts()
	}
	writeJSON(w, http.StatusOK, map[string]any{"active": active})
}

type testRequest struct {
	Kind string `json:"kind"`
}

// handleTest sends a real test notification or timeline to PushWard so the user
// can verify their key + device end to end from the Connect page.
func (a *App) handleTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "message": "method not allowed"})
		return
	}
	if a.settings.APIKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "PushWard API key not set"})
		return
	}

	var body testRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body) // default to notification on error

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	var (
		err error
		msg string
	)
	switch body.Kind {
	case "timeline":
		err = a.sendTestTimeline(ctx)
		msg = "Test timeline Live Activity sent — check your iPhone."
	default:
		// No metadata, unlike an alert push. Both ways cost something in the
		// apps, which pick the list of a source from its newest push. Without
		// an alert name, the Grafana source goes back to one list by thread
		// and drops its Firing count until the next alert push. With one, the
		// apps would count the test as an alert firing for good, since no
		// resolve ever follows it. The first lasts only until the next alert.
		req := pushward.SendNotificationRequest{
			Title:    "PushWard test",
			Subtitle: "Grafana",
			Body:     "Your Grafana → PushWard connection works.",
			ThreadID: "grafana",
			Source:   "grafana",
			Level:    firstNonEmpty(a.settings.NotifyLevel, pushward.LevelActive),
			Push:     pushward.BoolPtr(true),
		}
		// Sealed like the alert pushes, so the test also proves the key. A
		// key that does not parse fails the test instead of sending the
		// content-free alert the bridge falls back to.
		sealed, serr := bridge.SealNotification(a.settings.E2EKey, a.settings.E2EError, &req)
		if serr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": serr.Error()})
			return
		}
		err = a.pw.SendNotification(ctx, req)
		msg = "Test notification sent — check your iPhone."
		if sealed {
			msg = "Encrypted test notification sent with Key ID " + a.settings.E2EKey.KID() + ". Check your iPhone."
		}
	}
	// Unlike an alert push, the test does not fall back to a content-free
	// send: its job is to show what is wrong with the setup.
	var he *pushward.HTTPError
	if errors.As(err, &he) && he.Code == pushward.ErrCodeNotificationEncryptionUnavailable {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "This integration key belongs to an organization, and PushWard has not enabled encryption for organizations yet. Until it does, remove the encryption key or use a personal integration key; otherwise alert pushes arrive without their text."})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

// sendTestTimeline creates a short-lived timeline activity seeded with a
// synthetic rising series so the user sees the real sparkline rendering.
func (a *App) sendTestTimeline(ctx context.Context) error {
	const slug = "grafana-plugin-test"
	if err := a.pw.CreateActivity(ctx, slug, "PushWard Test Alert", a.settings.Priority,
		int(a.settings.CleanupDelay.Seconds()), 120); err != nil {
		return err
	}

	now := time.Now().Unix()
	const points = 12
	series := make([]pushward.HistoryPoint, 0, points)
	for i := points - 1; i >= 0; i-- {
		// A gentle sine-ish ramp from ~45 to ~92 so the sparkline has shape.
		frac := float64(points-1-i) / float64(points-1)
		v := 45 + 47*frac + 4*math.Sin(frac*math.Pi*2)
		series = append(series, pushward.HistoryPoint{
			Timestamp: now - int64(i*60),
			Value:     bridge.RoundValue(v, 1),
		})
	}

	content := pushward.Content{
		Template:    pushward.TemplateTimeline,
		Value:       map[string]float64{"test": series[len(series)-1].Value},
		History:     map[string][]pushward.HistoryPoint{"test": series},
		Subtitle:    "Grafana",
		AccentColor: pushward.SeverityColor(pushward.SeverityCritical),
		Icon:        pushward.SeverityIcon(pushward.SeverityCritical, "exclamationmark.triangle.fill"),
		Unit:        "%",
		State:       "Test alert firing",
		Smoothing:   &a.settings.Smoothing,
		Scale:       a.settings.Scale,
		Decimals:    &a.settings.Decimals,
	}
	return a.pw.UpdateActivity(ctx, slug, pushward.UpdateRequest{
		State:   pushward.StateOngoing,
		Content: content,
	})
}

// handleWebhook is the embedded-bridge entry point (the self-loop target). It
// answers 200 immediately so Grafana's alerting engine never retries, and hands
// the payload to the bridge for async processing. Only when the bridge's
// webhook queue is full does it answer 503, which Grafana sends again later.
func (a *App) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": "method not allowed"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": "bad request"})
		return
	}
	switch perr := a.bridge.ProcessWebhook(r.Context(), body); {
	case errors.Is(perr, bridge.ErrBusy):
		slog.Warn("grafana webhook queue full, answering 503 for Grafana to send it again")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "busy"})
		return
	case perr != nil:
		// Malformed payload: log and still 200 so the alerting engine doesn't
		// retry an un-parseable body forever.
		slog.Warn("invalid grafana webhook payload", "error", perr)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleActivities proxies the user's current Live Activities from PushWard.
// GET /activities is cursor-paginated via the opaque `after` token.
func (a *App) handleActivities(w http.ResponseWriter, r *http.Request) {
	a.proxyList(w, r, "/activities", "activities", "after")
}

// handleWidgets proxies the user's current PushWard widgets, so the Widgets
// management page can list what the engine is publishing. GET /widgets is
// unpaginated (no cursor), so it is fetched in a single request.
func (a *App) handleWidgets(w http.ResponseWriter, r *http.Request) {
	a.proxyList(w, r, "/widgets", "widgets", "")
}

// proxyList GETs a PushWard list endpoint and returns its items as a bare array
// under responseKey, so the frontend always receives `{responseKey: [...]}`.
// When cursorParam is non-empty the endpoint is cursor-paginated (/activities
// uses "after"): every page is followed and concatenated so the management table
// is never silently truncated to the first server page. Read-only; GET-only.
func (a *App) proxyList(w http.ResponseWriter, r *http.Request, upstreamPath, responseKey, cursorParam string) {
	if !requireGet(w, r) {
		return
	}
	if a.settings.APIKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "PushWard API key not set"})
		return
	}

	base := strings.TrimRight(a.settings.APIURL, "/") + upstreamPath
	items := []json.RawMessage{}
	cursor := ""
	// Safety bound: at the 100-item server page cap this covers 5,000 items, far
	// past any real per-user activity/widget count, while preventing an unbounded
	// loop if the server ever returned a self-referential cursor.
	const maxPages = 50
	for page := 0; page < maxPages; page++ {
		u := base
		if cursorParam != "" {
			q := url.Values{"limit": {"100"}}
			if cursor != "" {
				q.Set(cursorParam, cursor)
			}
			u += "?" + q.Encode()
		}

		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u, nil)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
			return
		}
		req.Header.Set("Authorization", "Bearer "+a.settings.APIKey)

		resp, err := a.httpClient.Do(req)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": err.Error()})
			return
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			// 502 whatever PushWard answered: passed through, a 401 reads to
			// Grafana's frontend as the user's own session expiring, and a 403
			// as the user lacking a role here.
			msg := "PushWard rejected the API key"
			if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
				msg = fmt.Sprintf("PushWard answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": msg})
			return
		}

		var env listEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "unexpected list response from PushWard"})
			return
		}
		for _, it := range env.Items {
			if t := bytes.TrimSpace(it); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
				items = append(items, it)
			}
		}
		// Stop on the last page, on an unpaginated endpoint, or if the server
		// echoed the same cursor (defensive: would otherwise loop).
		if cursorParam == "" || env.NextCursor == "" || env.NextCursor == cursor {
			break
		}
		cursor = env.NextCursor
		if page == maxPages-1 {
			slog.Warn("proxyList page cap reached; list may be truncated", "path", upstreamPath, "pages", maxPages)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{responseKey: items})
}

// handleHistory returns the backend's recent delivery log (newest first).
func (a *App) handleHistory(w http.ResponseWriter, r *http.Request) {
	if !requireGet(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": a.delivery.Entries()})
}

// handleStats returns the bridge delivery counters as JSON. It reads the same
// collectors Grafana exports at /metrics/plugins/pushward-alerts-app, so the
// Overview page shows real numbers without anyone configuring a Prometheus
// scrape. The counters reset when the plugin process restarts.
func (a *App) handleStats(w http.ResponseWriter, r *http.Request) {
	if !requireGet(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, a.metrics.Snapshot())
}
