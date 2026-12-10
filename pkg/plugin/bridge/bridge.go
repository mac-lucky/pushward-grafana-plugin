// Package bridge is the embedded Grafana→PushWard timeline bridge. It is ported
// from pushward-integrations/grafana/internal/{handler,metrics,poller}: a
// Grafana alerting webhook loops back into the plugin backend, the bridge
// resolves the alert's PromQL, queries history through the Grafana datasource
// proxy, builds a timeline Live Activity Content, and drives its lifecycle
// (create → ongoing updates via the poller → ended on resolve) against
// api.pushward.app using the shared/pushward wire contract.
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mac-lucky/pushward-integrations/shared/e2e"
	"github.com/mac-lucky/pushward-integrations/shared/pushward"
	"github.com/mac-lucky/pushward-integrations/shared/syncx"
	"github.com/mac-lucky/pushward-integrations/shared/text"
)

const (
	alertStatusFiring   = "firing"
	alertStatusResolved = "resolved"

	templateTimeline   = pushward.TemplateTimeline
	defaultWarningIcon = "exclamationmark.triangle.fill"
	resolvedIcon       = "checkmark.circle.fill"

	activeAlertCap = 500 // max concurrent tracked alerts; new entries are dropped when full
	// guessAnswerCap bounds the instances answered under one slug (see
	// guess), and with them the resolved rows: each is a notification on the
	// account's quota.
	guessAnswerCap = 32

	// Live Activity priorities for the severity label's ends, used when
	// Config.PriorityFromSeverity is on. A warning, an unknown severity and an
	// alert without the label keep the configured priority; PushWard evicts
	// lower priorities first when an account runs out of activity slots.
	priorityCritical = 10
	priorityLow      = 1

	// severityNone is the severity some rule sets give alerts that page no one
	// (kube-prometheus' Watchdog, InfoInhibitor). The bridge treats it as info.
	severityNone = "none"

	// Alert annotation keys the bridge reads to shape the timeline.
	annPrimarySeries = "pushward_primary_series"
	annUnit          = "pushward_unit"
	annSummary       = "summary"

	// LabelActivity is the alert label that overrides Config.ActivityMode for
	// its rule: "true" gives the alert a Live Activity, "false" a push
	// notification only. Any other value leaves the mode's default.
	LabelActivity = "pushward_activity"

	// Length caps for the optional "also send a notification" push. Subtitle/body
	// mirror the standalone relay's Grafana notification shape; the title cap
	// matches the server limit (notification_handler.go). Truncating the title is
	// defensive: alertname is <=256 today only because CreateActivity already
	// capped it, but that invariant shouldn't be load-bearing here.
	maxNotifyTitleRunes    = 256
	maxNotifySubtitleRunes = 80
	maxNotifyBodyRunes     = 120

	// webhookTimeout bounds slow Prometheus/PushWard calls for a single async
	// webhook so they can be interrupted rather than blocking indefinitely.
	webhookTimeout = 30 * time.Second

	// At most maxConcurrentWebhooks webhooks are processed at once, and up to
	// webhookQueueCap more wait for a slot, so a burst of alert groups (a
	// Grafana restart, a datasource outage) is worked off in turn. Only a
	// webhook past both gets ErrBusy, and Grafana sends it again.
	maxConcurrentWebhooks = 16
	webhookQueueCap       = 256

	// alertCheckInterval bounds how often the alertmanager backstop runs. It is
	// a safety net behind the webhook self-loop, so it stays conservative to
	// avoid hammering the alertmanager API even with many active alerts.
	alertCheckInterval = time.Minute

	// ackCancelTimeout bounds stopping the repeats of an acknowledged push on
	// resolve, so a slow cancel never holds up the resolved push behind it.
	ackCancelTimeout = 5 * time.Second

	// retractTimeout bounds taking an alert's push back on a resolve. The
	// retract client does not retry, so a throttled retract fails at once and
	// the resolve sends the resolved push instead of waiting out the rate limit.
	retractTimeout = 5 * time.Second

	// The ends without a resolved push to fall back on queue their retracts
	// (queueRetract): one at a time, waiting out the rate limit, each given up
	// retractWait after it was queued. The account gets 10 a minute after a
	// burst of 5, so the queue holds more than can go out in that time.
	retractWait     = 2 * time.Minute
	retractQueueCap = 32

	// What a push says in place of the alert when it cannot be encrypted.
	contentFreeFiring   = "Grafana alert firing"
	contentFreeResolved = "Grafana alert resolved"
	contentFreeBody     = "Encryption key invalid, check the PushWard plugin settings"
	contentFreeOrgBody  = "PushWard has not enabled encryption for organizations yet, check the PushWard plugin settings"
)

// Values of Config.ActivityMode.
const (
	// ActivityModeAll gives every alert a Live Activity unless its
	// pushward_activity label is "false". The empty mode means the same.
	ActivityModeAll = "all"
	// ActivityModeLabeled gives a Live Activity only to alerts whose
	// pushward_activity label is "true".
	ActivityModeLabeled = "labeled"
)

// GrafanaResolver resolves a Grafana alert rule's PromQL and reports firing
// state. Implemented by grafanaapi.Client; kept as an interface here so the
// bridge has no dependency on the concrete Grafana API client and is testable
// with a stub. nil disables auto-extract and the alertmanager backstop.
type GrafanaResolver interface {
	ExtractRuleUID(generatorURL string) string
	GetRuleQuery(ctx context.Context, ruleUID string) (expr, refID, datasourceUID string, err error)
	// HasToken reports whether FiringAlertNames can ask Grafana at all; the
	// backstop does nothing while it cannot.
	HasToken() bool
	// FiringAlertNames returns the alertname of every alert Grafana holds
	// active. An error means the list is unknown, never that none fire.
	FiringAlertNames(ctx context.Context) (map[string]bool, error)
}

// DeliveryLogger records a delivery outcome for the /history surface. Optional;
// a nil logger disables history recording.
type DeliveryLogger interface {
	Log(alertname, slug, action string, ok bool, detail string)
}

// Metrics counts bridge activity for the Prometheus counters. Optional; a nil
// Metrics disables counting.
type Metrics interface {
	IncAlertsReceived(n int)
	IncActivitiesCreated()
	IncPushesSent()
	IncErrors()
}

// Config holds timeline display and lifecycle settings for the bridge.
type Config struct {
	HistoryWindow   time.Duration
	Priority        int
	CleanupDelay    time.Duration
	StaleTimeout    time.Duration
	SeverityLabel   string
	DefaultSeverity string
	Smoothing       *bool
	Scale           string
	Decimals        *int
	// PriorityFromSeverity derives the activity priority from the severity
	// label (critical 10, info and none 1 or Priority if lower, the rest
	// Priority) and raises it when a more severe instance joins. Off: every
	// activity gets Priority.
	PriorityFromSeverity bool
	// ActivityMode decides which alerts get a Live Activity: ActivityModeAll
	// (or empty) every alert, ActivityModeLabeled only those labeled
	// pushward_activity="true"; the label overrides the mode either way (see
	// LabelActivity). An alert without a Live Activity still gets a push
	// notification when it fires and when it resolves, whatever AlsoNotify
	// says, so an alert routed here is never dropped.
	ActivityMode string
	// DatasourceUID is the datasource the poller queries. A rule query
	// resolved from Grafana is polled only when it targets this datasource;
	// otherwise the alert's timeline repeats its last webhook values.
	DatasourceUID string
	// CanPoll reports whether the account can afford the per-alert pollers,
	// one Live Activity update per alert per poll interval. Asked before
	// starting one; false leaves the timeline to the webhooks. Nil means yes.
	CanPoll func(context.Context) bool
	// AlsoNotify sends a normal push notification (banner / Lock Screen)
	// alongside the timeline Live Activity: one when an alert starts firing and
	// one when it resolves. Off by default.
	AlsoNotify bool
	// NotifyLevel is the interruption level applied to both the firing and
	// resolved AlsoNotify pushes: passive (Silent) / active (Normal) / critical
	// (Critical). Empty defaults to active.
	NotifyLevel string
	// Ack makes the firing AlsoNotify push repeat every AckRepeat seconds
	// until acknowledged or AckExpire passes; the resolve cancels it. Ignored
	// at the passive level, which the server refuses to acknowledge. Zero
	// seconds take the server defaults.
	Ack       bool
	AckRepeat int
	AckExpire int
	// RetractOnResolve takes the push of a resolved alert back from every
	// device of the account (its collapse id) instead of sending the resolved
	// push, which goes out only when the retract reaches no device. The paths
	// that end an alert without a resolved push retract it too. The pushes
	// then leave the alert name out of their metadata (sendAlertNotification).
	RetractOnResolve bool
	// E2EKey seals the title, subtitle and body of the AlsoNotify pushes,
	// which then go without their metadata. E2EKeyError is set instead when a
	// key is configured but unusable: the pushes then go out without the alert
	// text (see SealNotification).
	E2EKey      *e2e.Key
	E2EKeyError string
}

// Bridge receives Grafana webhook alert notifications and creates PushWard
// timeline activities with sparkline history.
type Bridge struct {
	pwClient *pushward.Client
	// noRetryClient makes the calls that must not wait out a rate limit: the
	// retract a resolve waits on (see retractTimeout) and the resolved rows
	// (sendResolvedRow), which would hold up the alerts after them.
	noRetryClient *pushward.Client
	metricsClient MetricsQuerier
	grafanaClient GrafanaResolver // nil if auto-extract disabled
	poller        *Poller
	deliveryLog   DeliveryLogger // nil if history recording disabled
	metrics       Metrics        // nil if metric counting disabled
	cfg           Config
	// started is when this instance of the plugin started: an alert that
	// fired before may have had its firing push from an earlier one (see
	// firedBefore).
	started time.Time

	mu     sync.Mutex
	active map[string]*alertState
	// ended holds, with when, the collapse ids whose alert pushes this
	// instance ended with RetractOnResolve on and has taken no firing alert
	// to push under since (see firedAgain), so a later resolve under one (a
	// late webhook, or another alert without a name) neither retracts again
	// nor sends. A queued retract that fails or is dropped forgets its id
	// again. At most activeAlertCap; the oldest goes first.
	ended map[string]time.Time
	// endedSlugs holds, with when, the slugs of the alerts this instance
	// ended (a resolve, the backstop, End; an alert without a Live Activity
	// only by the first two), so a resolve for one it no longer tracks
	// neither ends its Live Activity again nor sends a second resolved push.
	// A firing alert tracked under the slug again forgets it. At most
	// activeAlertCap; the oldest goes first.
	endedSlugs map[string]time.Time
	// pushedNoActivity holds, with when and the push's identity, the keys of
	// alerts whose firing AlsoNotify push went out without a Live Activity
	// because PushWard refused to create one. The next webhook still tries the
	// activity; one that gets it sends no second push, and one that fails
	// again renews the time. A resolve forgets the key, and so does the stale
	// sweep once no try failed for that long, moving it to standing. At most
	// activeAlertCap; the oldest goes first.
	pushedNoActivity map[string]firingPush
	// standing holds, with when and the push's identity, the keys of alerts
	// whose firing push this instance left on the devices when it stopped
	// tracking them without a resolved push: End, the stale sweep, and an
	// untracked resolve that leaves the alert alone because it fires again in
	// the same payload. Their next untracked resolve answers that push under
	// its identity, and the next firing alert tracked under the key takes the
	// identity over, so the apps file every push of the alert under the
	// instance the first one named. At most activeAlertCap; the oldest goes
	// first.
	standing map[string]firingPush
	// guessed holds, per slug, the instances answered with a resolved push or
	// row of an alert whose firing push may have named an instance this
	// instance does not know. It is a guess (guess.made) when an untracked
	// resolve sent the resolved push without knowing which instance the
	// firing push named, as after a restart: it went under the resolving
	// instance's own identity. End on an activity this instance does not
	// track makes one too. The untracked resolve of each other instance under
	// the slug then adds a resolved row to the inbox, without a push, under
	// its own (sendResolvedRow), so the instance the firing push named gets
	// one. An instance that fired before this instance of the plugin started
	// gets that row whenever it resolves, tracked or not (ownRow, guessRow):
	// an earlier one may have pushed under it. A firing alert tracked under
	// the slug again forgets the entry. At most activeAlertCap; the oldest
	// goes first.
	guessed  map[string]*guess
	retracts chan retractJob // see queueRetract
	// webhookSlots bounds the webhooks processed at once and webhookQueue
	// those taken, running or waiting (see ProcessWebhook).
	webhookSlots chan struct{}
	webhookQueue chan struct{}
	// retracting is the collapse id of the queued retract being made, and
	// cancelRetract stops it: a firing alert pushed under that id calls it
	// first.
	// retractsClosed is set once the queue stopped taking retracts.
	retracting     string
	cancelRetract  context.CancelCauseFunc
	retractsClosed bool

	wg       sync.WaitGroup // tracks in-flight async webhook processing
	bgWg     sync.WaitGroup // tracks sweeper/checker/retract-queue goroutines
	capDrops *syncx.DropCounter

	stop     context.CancelFunc // cancels the sweeper/checker/retract-queue context
	stopOnce sync.Once
}

type alertState struct {
	slug string
	// alertname is the real "alertname" label ("" for anonymous alerts whose
	// map key is the fingerprint). The alert-state checker matches on this, not
	// the map key, so it can't query a fingerprint as an alertname.
	alertname string
	// ruleUID is the Grafana alert-rule UID extracted from the alert's
	// generatorURL (empty when it can't be parsed). It's the preferred silence
	// matcher (__alert_rule_uid__) for the management UI's "Silence" action.
	ruleUID string
	// expr and refID are the alert's query, set once queryKnown by the first
	// webhook that resolved it (storeQuery); expr "" means none to poll.
	expr        string
	refID       string
	queryKnown  bool
	seriesLabel string
	// primary is the pushward_primary_series annotation captured at create time.
	// Stored so the terminal ENDED update (incl. the annotation-free alertmanager
	// backstop) caps to the same headline series the poller kept, instead of
	// pruning it as an orphan on the last frame.
	primary string
	// notifyOnly marks an alert that has no Live Activity, only its firing and
	// resolved pushes (Config.ActivityMode, LabelActivity). The first instance
	// decides it for the whole alert name; slug is then just its push tag.
	notifyOnly bool
	// pushedAs is the identity of the alert's firing push: the first
	// instance's, or with a create that failed earlier, the one that went out
	// then. Every resolved push of the alert carries it (alertMetadata).
	pushedAs *pushIdentity
	// priority is what the activity was created with or last raised to. It
	// only goes up while the alert is tracked.
	priority     int
	lastSeen     time.Time
	fingerprints map[string]struct{}
	// lastValues records the series keys + values most recently sent to the
	// server. Reused on resolve to keep keys stable across the firing→end
	// transition so the server's AccumulateHistory preserves accumulated
	// history instead of pruning it as an orphaned series.
	lastValues map[string]float64
	// repeat holds, per firing instance (fingerprint), the webhook values
	// the poller re-sends every tick for an alert with no query to poll
	// (expr ""), so its timeline keeps filling while it fires. An instance's
	// webhook replaces its entry, its resolve deletes it.
	repeat map[string]repeatSample
}

// firingPush is an entry of Bridge.pushedNoActivity or Bridge.standing: when
// it was recorded, and the identity the alert's firing push went out with.
type firingPush struct {
	at time.Time
	as *pushIdentity
}

// guess is an entry of Bridge.guessed: when it was made, whether it stands
// for a guess (made), and the instances (pushIdentity.key) answered under the
// slug since with a resolved push or row. At most guessAnswerCap of them
// (see answer).
type guess struct {
	at       time.Time
	made     bool
	answered map[string]struct{}
}

// repeatSample is one instance's latest webhook values and when they came.
type repeatSample struct {
	values map[string]float64
	at     time.Time
}

// retractJob is a queued retract of an alert's push (see queueRetract). mark
// is the ended entry of its collapse id it was queued under.
type retractJob struct {
	logger         *slog.Logger
	alertname, tag string
	mark, deadline time.Time
}

// errFiredAgain stops a queued retract whose alert fired again.
var errFiredAgain = errors.New("the alert fired again")

// ErrBusy is ProcessWebhook finding the queue full: the webhook was not
// processed and should be answered with a status Grafana retries.
var ErrBusy = errors.New("webhook queue full")

// NewBridge constructs the bridge and starts its background sweeper,
// alertmanager backstop and retract queue. Call Stop to tear them down. p is the per-alert poller
// (constructed by the caller with the same metrics querier); NewBridge wraps both its own and
// p's querier in a RoundingQuerier, so every timeline reading leaves rounded. gr may be nil to
// disable PromQL auto-extract and the alertmanager backstop; dl and m may be nil.
// rc makes the retracts a resolve waits on and the resolved rows, and should
// not retry (see Bridge.noRetryClient); the queued retracts go through pw,
// which waits out a 429.
func NewBridge(
	pw *pushward.Client,
	rc *pushward.Client,
	mq MetricsQuerier,
	gr GrafanaResolver,
	p *Poller,
	dl DeliveryLogger,
	m Metrics,
	cfg Config,
) *Bridge {
	if cfg.SeverityLabel == "" {
		cfg.SeverityLabel = "severity"
	}
	if cfg.DefaultSeverity == "" {
		cfg.DefaultSeverity = "warning"
	}
	b := &Bridge{
		pwClient:         pw,
		noRetryClient:    rc,
		metricsClient:    mq,
		grafanaClient:    gr,
		poller:           p,
		deliveryLog:      dl,
		metrics:          m,
		cfg:              cfg,
		started:          time.Now(),
		active:           make(map[string]*alertState),
		ended:            make(map[string]time.Time),
		endedSlugs:       make(map[string]time.Time),
		pushedNoActivity: make(map[string]firingPush),
		standing:         make(map[string]firingPush),
		guessed:          make(map[string]*guess),
		retracts:         make(chan retractJob, retractQueueCap),
		webhookSlots:     make(chan struct{}, maxConcurrentWebhooks),
		webhookQueue:     make(chan struct{}, maxConcurrentWebhooks+webhookQueueCap),
		capDrops:         syncx.NewDropCounter(100),
	}
	// Rounded here rather than by the caller, so no wiring can send a raw
	// 88.42464668357734: history and final values go through b.metricsClient,
	// polled ones through p, the webhook's through roundValue.
	if mq != nil {
		b.metricsClient = RoundingQuerier{Q: mq, Decimals: b.decimals()}
	}
	if p != nil {
		if p.metricsClient != nil {
			p.metricsClient = RoundingQuerier{Q: p.metricsClient, Decimals: b.decimals()}
		}
		p.SetUpdateCallback(b.recordPollerValues)
	}

	ctx, cancel := context.WithCancel(context.Background())
	b.stop = cancel
	b.startSweeper(ctx, cfg.StaleTimeout)
	b.startAlertChecker(ctx, alertCheckInterval)
	b.startRetracts(ctx)
	return b
}

// Stop cancels the background sweeper/checker and the retract queue (a retract
// in flight is abandoned, the queued ones and any queued later are dropped and
// recorded: after a settings save the next instance already serves, and a
// retract made now could take down a firing push it sent), stops all pollers, and
// waits for in-flight webhook processing and background goroutines to finish.
// Safe to call multiple times.
func (b *Bridge) Stop() {
	b.stopOnce.Do(func() {
		if b.stop != nil {
			b.stop()
		}
		// Drain in-flight webhook goroutines (producers) BEFORE stopping the
		// pollers (consumers): a webhook still in flight can start a poller,
		// and a Start that wins the race after StopAll would insert a cancel
		// that nothing invokes again, leaving Wait blocked forever.
		b.wg.Wait()
		if b.poller != nil {
			b.poller.StopAll()
			b.poller.Wait()
		}
		b.bgWg.Wait()
	})
}

// ActiveCount returns the number of currently tracked alerts.
func (b *Bridge) ActiveCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.active)
}

// recordPollerValues is invoked by the poller after each successful poll. It
// stores the values under the matching alertState so they can be reused on
// resolve to preserve accumulated history.
func (b *Bridge) recordPollerValues(slug string, values map[string]float64) {
	if len(values) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, state := range b.active {
		if state.slug == slug {
			state.lastValues = values
			return
		}
	}
}

type webhookPayload struct {
	Status string  `json:"status"`
	Alerts []alert `json:"alerts"`
}

type alert struct {
	Status       string             `json:"status"`
	Labels       map[string]string  `json:"labels"`
	Annotations  map[string]string  `json:"annotations"`
	Values       map[string]float64 `json:"values"`
	StartsAt     string             `json:"startsAt"`
	Fingerprint  string             `json:"fingerprint"`
	GeneratorURL string             `json:"generatorURL"`
	// SilenceURL and ValueString only go into a push's metadata
	// (alertMetadata).
	SilenceURL  string `json:"silenceURL"`
	ValueString string `json:"valueString"`
	// pushedAs is not in the webhook: a push sets it to the identity the
	// alert's first firing push went out with (alertMetadata).
	pushedAs *pushIdentity
}

// withIdentity is a for a push about an alert whose firing push went out
// with id; a itself when id is nil (not known).
func (a alert) withIdentity(id *pushIdentity) alert {
	if id != nil {
		a.pushedAs = id
	}
	return a
}

// ProcessWebhook parses a Grafana alerting webhook payload and processes its
// firing/resolved alerts asynchronously. It returns at once: parse errors are
// returned for logging (the resource handler still answers 200 so Grafana does
// not retry), and valid payloads are handed to a background goroutine bounded by
// webhookTimeout once one of the maxConcurrentWebhooks slots is free. When
// webhookQueueCap more already wait for one, it returns ErrBusy instead.
func (b *Bridge) ProcessWebhook(_ context.Context, rawJSON []byte) error {
	var payload webhookPayload
	if err := json.Unmarshal(rawJSON, &payload); err != nil {
		return err
	}

	select {
	case b.webhookQueue <- struct{}{}:
	default:
		return ErrBusy
	}
	b.wg.Add(1) // Stop waits for the queued webhooks too

	if b.metrics != nil {
		b.metrics.IncAlertsReceived(len(payload.Alerts))
	}

	go func() { // #nosec G118 -- the request context ends when the handler answers 200; webhookTimeout bounds this work and b.wg waits for it
		defer b.wg.Done()
		defer func() { <-b.webhookQueue }()
		b.webhookSlots <- struct{}{}
		defer func() { <-b.webhookSlots }()
		// Use a bounded background context so slow Prometheus/PushWard calls can
		// still be interrupted on shutdown rather than blocking indefinitely.
		ctx, cancel := context.WithTimeout(context.Background(), webhookTimeout)
		defer cancel()
		b.handleAlerts(ctx, payload.Alerts)
	}()
	return nil
}

// handleAlerts processes the alerts of one webhook, in their order.
func (b *Bridge) handleAlerts(ctx context.Context, alerts []alert) {
	priorities := b.payloadPriorities(alerts)
	// No resolve may retract a collapse id that also fires in this
	// payload: the retract lands late and would take the firing push.
	noRetract := make(map[string]bool)
	for _, a := range alerts {
		if a.Status == alertStatusFiring {
			noRetract[alertCollapseID(a.Labels["alertname"])] = true
		}
	}
	for _, a := range alerts {
		switch a.Status {
		case alertStatusFiring:
			b.handleFiring(ctx, a, priorities)
		case alertStatusResolved:
			b.handleResolved(ctx, a, noRetract)
		}
	}
}

// payloadPriorities maps the key of each firing alert in one webhook to the
// highest priority among that key's alerts, so an activity (re)created from a
// mixed group starts at its most severe instance rather than at whichever one
// Grafana listed first. nil when the priority does not follow the severity.
func (b *Bridge) payloadPriorities(alerts []alert) map[string]int {
	if !b.cfg.PriorityFromSeverity {
		return nil
	}
	out := make(map[string]int)
	for _, a := range alerts {
		if a.Status != alertStatusFiring {
			continue
		}
		k, p := alertKey(a), b.priorityFor(a)
		if cur, ok := out[k]; ok {
			p = max(p, cur)
		}
		out[k] = p
	}
	return out
}

// handleFiring processes one firing alert. priorities is the payload's
// per-key maximum from payloadPriorities; nil leaves each alert at its own.
func (b *Bridge) handleFiring(ctx context.Context, a alert, priorities map[string]int) {
	if a.Fingerprint == "" {
		slog.Warn("alert has empty fingerprint, skipping")
		return
	}

	mapKey := alertKey(a)
	alertname := a.Labels["alertname"]
	if alertname == "" {
		alertname = "Grafana Alert"
	}
	slug := makeSlug(mapKey)
	logger := slog.With("alertname", alertname, "slug", slug, "fingerprint", a.Fingerprint)

	seriesLabel := a.Annotations["pushward_series_label"]

	priority := b.priorityFor(a)
	if p, ok := priorities[mapKey]; ok {
		priority = max(priority, p)
	}
	// raise is set when a tracked activity has to go up to a more severe
	// instance's priority. Stored only once the server has taken it.
	var raise *int

	// Check-and-mark: reserve the slot before releasing the lock to prevent
	// duplicate creates from concurrent webhooks.
	b.mu.Lock()
	existing := b.active[mapKey]
	isNew := existing == nil
	var notifyOnly bool
	// expr and refID are the alert's query, resolved once per alert (see
	// storeQuery); expr "" means its poller only repeats webhook values.
	// pollLast is what the query poller last sent.
	var expr, refID string
	var queryKnown bool
	var pollLast map[string]float64
	if isNew {
		if len(b.active) >= activeAlertCap {
			b.mu.Unlock()
			if n, shouldLog := b.capDrops.Drop(); shouldLog {
				logger.Warn("active alert cap reached, dropping firing alert",
					"cap", activeAlertCap, "total_dropped", n)
			}
			return
		}
		notifyOnly = !b.wantsActivity(a)
		delete(b.endedSlugs, slug)
		delete(b.guessed, slug)
		if p, ok := b.standing[mapKey]; ok {
			// A firing push of the alert still stands: this alert's pushes go
			// out under its identity, so the resolve answers both.
			delete(b.standing, mapKey)
			a = a.withIdentity(p.as)
		}
		if notifyOnly || b.cfg.AlsoNotify {
			// A firing push follows (for a Live Activity alert, only after
			// the activity calls), so no queued retract may go out first.
			b.firedAgain(alertCollapseID(alertname))
		}
		b.active[mapKey] = &alertState{
			slug: slug, alertname: a.Labels["alertname"], ruleUID: b.ruleUIDFor(a),
			seriesLabel: seriesLabel, primary: a.Annotations[annPrimarySeries],
			notifyOnly:   notifyOnly,
			pushedAs:     identityOf(a),
			priority:     priority,
			lastSeen:     time.Now(),
			fingerprints: map[string]struct{}{a.Fingerprint: {}},
		}
	} else {
		existing.lastSeen = time.Now()
		existing.fingerprints[a.Fingerprint] = struct{}{}
		notifyOnly = existing.notifyOnly
		expr, refID, queryKnown = existing.expr, existing.refID, existing.queryKnown
		pollLast = existing.lastValues
		if !notifyOnly && priority > existing.priority {
			raise = &priority
		}
	}
	b.mu.Unlock()

	if notifyOnly {
		// No Live Activity: one push when the alert starts firing, none on
		// the repeats, the resolve sends the other.
		if isNew {
			b.notifyFiring(ctx, logger, a, mapKey, slug, alertname)
		}
		return
	}

	if !queryKnown {
		e, r := b.resolveQuery(ctx, a)
		expr, refID = b.storeQuery(mapKey, e, r)
	}

	// pushed is set when the firing push went out when an earlier create failed.
	var pushed bool
	if isNew {
		err := b.pwClient.CreateActivity(ctx, slug, alertname, priority,
			int(b.cfg.CleanupDelay.Seconds()), int(b.cfg.StaleTimeout.Seconds()))
		if err != nil {
			// Untracked again, so the next webhook tries the activity again.
			// The push the user asked for goes out now, once for the alert,
			// unless a resolve handled while the create was in flight took the
			// alert already. Each failed try renews the key, so the stale sweep
			// does not forget it while the alert keeps firing.
			b.mu.Lock()
			_, still := b.active[mapKey]
			delete(b.active, mapKey)
			push := false
			if still && b.cfg.AlsoNotify {
				push = b.markPushedNoActivity(mapKey, a)
			}
			b.mu.Unlock()
			logger.Error("failed to create activity", "error", err)
			b.recordError()
			b.record(alertname, slug, "create", false, err.Error())
			if push {
				// No deep link: the server knows no activity under slug.
				b.sendAlertNotification(ctx, logger, a, "", slug, alertname, false, b.ackEnabled())
				// A later webhook whose create worked forgets the key but
				// tracks the alert, so either one means it still fires.
				b.endPushIfGone(ctx, logger, a, mapKey, alertname, slug, false, func() bool {
					_, pushed := b.pushedNoActivity[mapKey]
					_, tracked := b.active[mapKey]
					return pushed || tracked
				})
			}
			return
		}
		b.mu.Lock()
		var earlier firingPush
		earlier, pushed = b.pushedNoActivity[mapKey]
		delete(b.pushedNoActivity, mapKey)
		if state, ok := b.active[mapKey]; ok && pushed {
			// The push that went out then is the one the resolve ends, and
			// this webhook may lead with another instance.
			state.pushedAs = earlier.as
		}
		b.mu.Unlock()
		logger.Info("activity created")
		b.recordActivityCreated()
		b.record(alertname, slug, "created", true, "")
	}

	severity := b.resolveSeverity(a)

	// Optionally fire a normal push notification once per new alert. Deferred so
	// it runs after the timeline create/update rather than ahead of it: the push
	// call retries internally under the shared webhook deadline, so sending it
	// inline would delay - and on a degraded /notifications endpoint could cancel
	// - the core Live Activity update. Deferring also covers the no-values early
	// return, so the user is still notified when the alert carries no values yet.
	if isNew && b.cfg.AlsoNotify && !pushed {
		defer func() {
			b.sendAlertNotification(ctx, logger, a, slug, slug, alertname, false, b.ackEnabled())
			b.cancelAckIfGone(ctx, logger, a, mapKey, alertname, slug, false)
		}()
	}

	// For new alerts, fetch history first so we can derive current values with
	// proper metric labels instead of Grafana expression ref IDs (B, C).
	var history map[string][]pushward.HistoryPoint
	if isNew && expr != "" {
		history = b.fetchHistoryAll(ctx, logger, expr, seriesLabel)
	}

	var values map[string]float64
	switch {
	case len(history) > 0:
		values = latestValues(history)
	case !isNew && expr != "":
		// A repeat webhook for an alert the poller queries. Its series are
		// keyed by metric labels and the webhook's by ref ID, so sending the
		// webhook's would prune the polled history as orphans server-side.
		values = b.finalValues(ctx, expr, seriesLabel, pollLast)
	default:
		values = b.resolveValues(a, refID, seriesLabel)
	}

	if len(values) == 0 {
		logger.Warn("no values available, skipping initial update (poller will seed and populate)",
			"expr_resolved", expr != "", "refID", refID)
		if isNew && expr != "" && b.canPoll(ctx) {
			// Hand the timeline template/styling to the poller so it seeds the
			// activity on its first tick that yields values — otherwise the
			// activity would be left on the generic template while ONGOING. (A
			// timeline seed with empty values would be rejected 422, so we can't
			// seed here.)
			seed := b.buildContent(a, severity, nil)
			if b.startPollerIfTracked(mapKey, slug, expr, seriesLabel, a.Annotations[annPrimarySeries], &seed) {
				logger.Info("poller started (will seed on first values)")
			}
		}
		if raise != nil {
			// No timeline update to carry the new priority, so patch it alone.
			if err := b.pwClient.PatchActivity(ctx, slug, pushward.PatchRequest{Priority: raise}); err != nil {
				logger.Error("failed to raise activity priority", "priority", *raise, "error", err)
				b.recordError()
				b.record(alertname, slug, "priority", false, err.Error())
				return
			}
			b.storePriority(mapKey, *raise)
		}
		return
	}

	primary := a.Annotations[annPrimarySeries]
	if capped, trimmed := capSeries(values, primary); trimmed {
		logger.Warn("timeline series capped to server limit",
			"limit", maxTimelineSeries, "dropped", len(values)-len(capped))
		values = capped
		history = capHistory(history, values)
	}

	content := b.buildContent(a, severity, values)
	content.History = history

	err := b.pwClient.UpdateActivity(ctx, slug, pushward.UpdateRequest{
		State:    pushward.StateOngoing,
		Content:  content,
		Priority: raise,
	})
	if err != nil {
		logger.Error("failed to update activity", "error", err)
		b.recordError()
		b.record(alertname, slug, "firing", false, err.Error())
		return
	}
	b.recordPushSent()
	b.record(alertname, slug, "firing", true, content.State)

	if raise != nil {
		b.storePriority(mapKey, *raise)
	}

	// Only seed lastValues from the initial history fetch — values from the
	// webhook payload use Grafana ref-ID keys that differ from the poller's
	// metric-derived keys. Letting a re-fire overwrite would drop accumulated
	// history on resolve. An alert with no query to poll repeats the
	// webhook's values instead, per instance (see repeatValues).
	b.mu.Lock()
	if state, ok := b.active[mapKey]; ok {
		if len(history) > 0 {
			state.lastValues = values
		}
		if expr == "" {
			if state.repeat == nil {
				state.repeat = make(map[string]repeatSample)
			}
			state.repeat[a.Fingerprint] = repeatSample{values: values, at: time.Now()}
		}
	}
	b.mu.Unlock()

	// On every webhook, not only the first: the first may have had no values,
	// and a poller stops itself when PushWard refuses its updates (quota,
	// preempted activity), so the next webhook is what brings it back. Both
	// starts are no-ops while a poller runs.
	if !b.canPoll(ctx) {
		return
	}
	if expr != "" {
		if b.startPollerIfTracked(mapKey, slug, expr, seriesLabel, primary, nil) {
			logger.Info("poller started")
		}
	} else if b.startRepeatIfTracked(mapKey, slug, primary) {
		logger.Info("no query to poll, repeating the last values until resolved")
	}
}

// canPoll reports whether the account can afford a poller: each tick spends
// one Live Activity update, which a capped (free) account has a few hundred of
// a month. Nil Config.CanPoll means yes.
func (b *Bridge) canPoll(ctx context.Context) bool {
	return b.cfg.CanPoll == nil || b.cfg.CanPoll(ctx)
}

// storeQuery records the query resolved for the alert under mapKey unless one
// is recorded already, and returns the recorded one. The first webhook to
// resolve it wins, so concurrent instances agree on one query, and later
// webhooks reuse it rather than asking Grafana again, where a transient
// failure would switch the timeline's series keys. Untracked: returns its own.
func (b *Bridge) storeQuery(mapKey, expr, refID string) (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	state, ok := b.active[mapKey]
	if !ok {
		return expr, refID
	}
	if !state.queryKnown {
		state.expr, state.refID, state.queryKnown = expr, refID, true
	}
	return state.expr, state.refID
}

// notifyFiring sends the firing push of an alert that has no Live Activity.
// It carries no deep link: there is no activity to open, and a slug the server
// does not know is a 422 that loses the whole push. slug still tags it, so the
// resolve can stop its repeats.
func (b *Bridge) notifyFiring(ctx context.Context, logger *slog.Logger, a alert, mapKey, slug, alertname string) {
	b.sendAlertNotification(ctx, logger, a, "", slug, alertname, false, b.ackOn())
	b.cancelAckIfGone(ctx, logger, a, mapKey, alertname, slug, true)
}

// cancelAckIfGone ends what the firing push just sent for a, the alert under
// mapKey, left on the devices when the alert is no longer tracked: a resolve
// handled while that push was still pending had nothing to end yet, and its
// resolved push went out first. It stops the repeats, with RetractOnResolve
// takes the push back, and otherwise adds a resolved row after it (see
// endPushIfGone). notifyOnly says whether the alert has no Live Activity.
func (b *Bridge) cancelAckIfGone(ctx context.Context, logger *slog.Logger, a alert, mapKey, alertname, slug string, notifyOnly bool) {
	b.endPushIfGone(ctx, logger, a, mapKey, alertname, slug, notifyOnly, func() bool {
		_, ok := b.active[mapKey]
		return ok
	})
}

// endPushIfGone is cancelAckIfGone with isTracked, called under b.mu, saying
// whether the alert is still there.
func (b *Bridge) endPushIfGone(ctx context.Context, logger *slog.Logger, a alert, mapKey, alertname, slug string, notifyOnly bool, isTracked func() bool) {
	ack, retract, rows := b.ackFor(notifyOnly), b.retractFor(notifyOnly), b.rowsFor(notifyOnly)
	if !ack && !retract && !rows {
		return
	}
	b.mu.Lock()
	tracked := isTracked()
	_, standing := b.standing[mapKey]
	if !tracked && retract {
		b.endedOnce(alertCollapseID(alertname))
	}
	b.mu.Unlock()
	if tracked {
		return
	}
	b.cancelAck(ctx, logger, alertname, slug, ack)
	if retract {
		b.queueRetract(logger, alertname, slug)
	}
	if rows && !standing {
		// The push is the newest under its key, after the resolved push, so
		// the apps would count the alert as firing. A push left standing (End,
		// the stale sweep) is no such case: its alert has not resolved, and
		// the resolve that comes answers it.
		b.sendResolvedRow(ctx, logger, namedAlert(a.Labels["alertname"], identityOf(a)), alertname)
	}
}

// wantsActivity reports whether a, as the first instance of its alert, gets a
// Live Activity: its pushward_activity label when that says true or false (in
// any case), otherwise the configured mode.
func (b *Bridge) wantsActivity(a alert) bool {
	switch strings.ToLower(strings.TrimSpace(a.Labels[LabelActivity])) {
	case "true":
		return true
	case "false":
		return false
	}
	return b.cfg.ActivityMode != ActivityModeLabeled
}

// storePriority records a priority the server accepted for the alert under
// mapKey. It never lowers it: two webhooks raising at once may land in either
// order.
func (b *Bridge) storePriority(mapKey string, priority int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if state, ok := b.active[mapKey]; ok {
		state.priority = max(state.priority, priority)
	}
}

// startPollerIfTracked starts the per-alert poller for slug only while the alert
// is still tracked, holding b.mu across the presence check and the Start. A
// concurrent resolved webhook deletes the entry under b.mu and then calls
// poller.Stop without it, so holding b.mu here means the two interleave cleanly:
// either Start runs first (the poller lands in p.active and the later Stop
// cancels it) or the entry is already gone (we skip Start). That closes the
// window where a resolved racing an in-flight firing-create could leave a poller
// running forever against an already-ended activity. poller.StartWithSeed
// takes only p.mu, never b.mu, so there is no lock-ordering cycle. Returns whether
// a poller was started.
func (b *Bridge) startPollerIfTracked(mapKey, slug, expr, seriesLabel, primary string, seed *pushward.Content) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.active[mapKey]; !ok {
		return false // resolved or swept while this firing was still in flight
	}
	return b.poller.StartWithSeed(slug, expr, seriesLabel, primary, seed)
}

// startRepeatIfTracked starts the poller that re-sends the stored webhook
// values of the alert under mapKey, under the same b.mu guard as
// startPollerIfTracked, and reports whether it started one. The fetch reads
// them under b.mu on each tick (never while the poller holds p.mu) and finds
// nothing once the alert is gone.
func (b *Bridge) startRepeatIfTracked(mapKey, slug, primary string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.active[mapKey]; !ok {
		return false
	}
	return b.poller.StartRepeat(slug, primary, func(context.Context) (map[string]float64, error) {
		return b.repeatValues(mapKey), nil
	})
}

// repeatValues returns what the repeat of the alert under mapKey sends next:
// the latest webhook values among its instances still firing, nil once the
// alert is gone. Several instances share the ref-ID series key, so only one
// of them can be on the timeline at a time.
func (b *Bridge) repeatValues(mapKey string) map[string]float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	state, ok := b.active[mapKey]
	if !ok {
		return nil
	}
	var latest repeatSample
	for _, s := range state.repeat {
		if s.at.After(latest.at) {
			latest = s
		}
	}
	return latest.values
}

// handleResolved processes one resolved alert. noRetract holds the collapse
// ids its payload must not retract (see ProcessWebhook). A resolve under an
// id this instance ended already (Bridge.ended) sends nothing under it, so a
// payload retracts each id once; when that end's queued retract then fails,
// such a resolve (another alert without a name) has no resolved push to fall
// back on.
func (b *Bridge) handleResolved(ctx context.Context, a alert, noRetract map[string]bool) {
	if a.Fingerprint == "" {
		slog.Warn("alert has empty fingerprint, skipping")
		return
	}

	mapKey := alertKey(a)
	alertname := a.Labels["alertname"]
	if alertname == "" {
		alertname = "Grafana Alert"
	}
	slug := makeSlug(mapKey)
	logger := slog.With("alertname", alertname, "slug", slug, "fingerprint", a.Fingerprint)

	id := alertCollapseID(alertname)
	b.mu.Lock()
	state, exists := b.active[mapKey]
	if !exists {
		// Not tracked, typically because a settings save recreated the
		// plugin while the alert was firing, or because the backstop, the
		// sweep or End got there first (then endedSlugs says so for all but
		// the sweep). The tag is derived from the alert, so the repeats of
		// its push can still be stopped, and the slug, so its Live Activity
		// can still be ended. Without the instance list there is no telling
		// whether this was the last instance: with a contact point grouped
		// per instance, one instance resolving after a settings save also
		// stops the repeats of those still firing, ends their activity, and
		// a retract takes their push back too. Accepted; the next firing
		// webhook brings them back. The labels tell which kind of push it
		// was, if one was sent.
		notifyOnly := !b.wantsActivity(a)
		rows := b.rowsFor(notifyOnly)
		// The firing push this resolve answers, when this instance knows it:
		// one sent when the create failed, or one an end left standing.
		// Without it, this instance's identity is the best guess.
		p, known := b.pushedNoActivity[mapKey]
		delete(b.pushedNoActivity, mapKey)
		if !known {
			p, known = b.standing[mapKey]
		}
		if noRetract[id] {
			// The alert name fires in this payload: left alone, and the
			// firing alert takes the push over. This instance still gets
			// the row it may be owed (ownRow, guessRow).
			var row bool
			if known {
				b.markStanding(mapKey, p.as)
				row = rows && b.ownRow(slug, a, p.as)
			} else {
				row = rows && b.guessRow(slug, a)
			}
			b.mu.Unlock()
			b.cancelAck(ctx, logger, alertname, slug, b.ackFor(notifyOnly))
			if row {
				b.sendResolvedRow(ctx, logger, a, alertname)
			}
			return
		}
		delete(b.standing, mapKey)
		retract := b.retractFor(notifyOnly) && b.endedOnce(id)
		first := markOnce(b.endedSlugs, slug)
		// unanswered: a firing push may name this instance (guessRow), and
		// it has no resolved push or row since. own: the push or row goes
		// under the firing push's identity, and this instance is owed a row
		// under its own (ownRow).
		var unanswered, own bool
		if known {
			own = rows && b.ownRow(slug, a, p.as)
		} else {
			if first {
				b.markGuessed(slug)
			}
			unanswered = b.guessRow(slug, a)
		}
		b.mu.Unlock()
		b.cancelAck(ctx, logger, alertname, slug, b.ackFor(notifyOnly))
		if retract {
			b.queueRetract(logger, alertname, slug)
		}
		linkSlug := ""
		if first && !notifyOnly && b.endUntracked(ctx, logger, a, slug, alertname) {
			linkSlug = slug
		}
		if !rows {
			return // nothing to answer, or the queued retract takes the push back
		}
		answer := a.withIdentity(p.as)
		switch {
		case first:
			b.sendAlertNotification(ctx, logger, answer, linkSlug, slug, alertname, true, false)
		case known || unanswered:
			// Ended already, by End or by the resolve of another instance:
			// the user heard of the end, the apps still need the row, under
			// the firing push's identity or, with none known, under this
			// instance's, which a firing push may name.
			b.sendResolvedRow(ctx, logger, answer, alertname)
		}
		if own {
			b.sendResolvedRow(ctx, logger, a, alertname)
		}
		return
	}

	delete(state.fingerprints, a.Fingerprint)
	delete(state.repeat, a.Fingerprint) // stop repeating a resolved instance's value

	if len(state.fingerprints) > 0 {
		remaining := len(state.fingerprints)
		row := b.rowsFor(state.notifyOnly) && b.ownRow(slug, a, state.pushedAs)
		b.mu.Unlock()
		logger.Info("instance resolved, other instances still firing", "remaining", remaining)
		if row {
			b.sendResolvedRow(ctx, logger, a, alertname)
		}
		return
	}

	// All instances resolved — capture state and clean up.
	refID := state.refID
	seriesLabel := state.seriesLabel
	expr := state.expr
	lastValues := state.lastValues
	primary := state.primary
	notifyOnly := state.notifyOnly
	pushedAs := state.pushedAs
	// The resolved push goes under pushedAs; own is a row under this
	// instance's identity besides.
	own := b.rowsFor(notifyOnly) && b.ownRow(slug, a, pushedAs)
	delete(b.active, mapKey)
	delete(b.pushedNoActivity, mapKey)
	markOnce(b.endedSlugs, slug)
	retract := !noRetract[id]
	// Another alert under the id (one without a name) was ended already, and
	// what this one showed under it went with that.
	quiet := retract && b.retractFor(notifyOnly) && !b.endedOnce(id)
	b.mu.Unlock()
	if quiet {
		b.cancelAck(ctx, logger, alertname, slug, b.ackFor(notifyOnly))
	}

	if notifyOnly {
		if !quiet {
			b.sendResolved(ctx, logger, a.withIdentity(pushedAs), "", slug, alertname, true, retract)
		}
		if own {
			b.sendResolvedRow(ctx, logger, a, alertname)
		}
		return
	}

	// Wait for a tick already in flight: its ONGOING patch landing after the
	// ENDED update below would bring the activity back.
	b.poller.StopAndWait(slug)

	severity := b.resolveSeverity(a)

	// Reuse the same series keys the poller was sending so the server's
	// AccumulateHistory keeps the accumulated history instead of pruning it as
	// an orphan series on the final update.
	// Without a query, lastValues are only the repeated firing values; the
	// resolve's own are fresher and keyed the same way.
	values := b.finalValues(ctx, expr, seriesLabel, lastValues)
	if expr == "" || len(values) == 0 {
		if v := b.resolveValues(a, refID, seriesLabel); len(v) > 0 {
			values = v
		}
	}
	values, _ = capSeries(values, primary)

	content := b.buildContent(a, severity, values)
	content.Icon = resolvedIcon
	content.AccentColor = pushward.ColorGreen

	ended := true
	if err := b.pwClient.UpdateActivity(ctx, slug, pushward.UpdateRequest{
		State:   pushward.StateEnded,
		Content: content,
	}); err != nil {
		ended = false
		logger.Error("failed to end activity", "error", err)
		b.recordError()
		b.record(alertname, slug, "resolved", false, err.Error())
	} else {
		logger.Info("activity ended")
		b.recordPushSent()
		b.record(alertname, slug, "resolved", true, "")
	}

	// Fire the passive "resolved" push regardless of the ended-update outcome: if
	// that update failed the activity is still live on-device, which is exactly
	// when the user most needs the resolved notification, so it is not retracted.
	//
	// Drop the deep link in that case, though: the likeliest reason the end
	// update failed is that the activity is gone server-side, and a slug that
	// does not resolve is a 422 that loses the whole notification.
	if b.cfg.AlsoNotify && !quiet {
		linkSlug := slug
		if !ended {
			linkSlug = ""
		}
		b.sendResolved(ctx, logger, a.withIdentity(pushedAs), linkSlug, slug, alertname, false, ended && retract)
	}
	if own {
		b.sendResolvedRow(ctx, logger, a, alertname)
	}
}

// endUntracked ends the Live Activity of a resolved alert this instance does
// not track, which a previous instance (before a settings save or restart)
// left showing it firing, and reports whether the end went through, so the
// resolved push the caller sends links only to an activity that took it. The
// caller stopped the acknowledge repeats. The update carries no values: the
// timeline's series may be keyed by the poller's metric labels, and the
// webhook's ref-ID keys would prune them as orphans, while left out the merge
// keeps what the activity shows. A 404 says there is no activity to end.
func (b *Bridge) endUntracked(ctx context.Context, logger *slog.Logger, a alert, slug, alertname string) bool {
	b.poller.StopAndWait(slug) // a stale sweep's poller may still be ticking
	content := b.buildContent(a, b.resolveSeverity(a), nil)
	content.Icon = resolvedIcon
	content.AccentColor = pushward.ColorGreen

	err := b.pwClient.UpdateActivity(ctx, slug, pushward.UpdateRequest{State: pushward.StateEnded, Content: content})
	var he *pushward.HTTPError
	if errors.As(err, &he) && he.StatusCode == http.StatusUnprocessableEntity {
		// An activity whose first timeline update never landed has no values,
		// so a timeline update without them fails; the state alone still ends it.
		err = b.pwClient.PatchActivity(ctx, slug, pushward.PatchRequest{State: pushward.StateEnded})
	}
	switch {
	case err == nil:
		logger.Info("activity of an untracked alert ended")
		b.recordPushSent()
		b.record(alertname, slug, "resolved", true, "")
		return true
	case errors.As(err, &he) && he.StatusCode == http.StatusNotFound:
		logger.Info("no activity to end for the untracked alert")
	default:
		logger.Error("failed to end activity", "error", err)
		b.recordError()
		b.record(alertname, slug, "resolved", false, err.Error())
	}
	return false
}

// finalValues returns the values to send on the terminal ENDED update, keyed by
// the same series keys the poller was using so the server preserves history.
// Prefers a fresh instant query; falls back to the last values recorded from the
// poller / firing update.
func (b *Bridge) finalValues(ctx context.Context, expr, seriesLabel string, lastValues map[string]float64) map[string]float64 {
	if expr != "" && b.metricsClient != nil {
		points, err := b.metricsClient.QueryInstantAll(ctx, expr, time.Now())
		if err == nil && len(points) > 0 {
			values := make(map[string]float64, len(points))
			for _, lp := range points {
				key := SeriesKey(lp.Labels, seriesLabel)
				values[key] = lp.Point.Value
			}
			return values
		}
	}
	return lastValues
}

func (b *Bridge) resolveQuery(ctx context.Context, a alert) (expr, refID string) {
	if q, ok := a.Annotations["pushward_query"]; ok && q != "" {
		refID = a.Annotations["pushward_ref_id"]
		return q, refID
	}

	if b.grafanaClient != nil {
		ruleUID := b.grafanaClient.ExtractRuleUID(a.GeneratorURL)
		if ruleUID != "" {
			rqExpr, rqRefID, dsUID, err := b.grafanaClient.GetRuleQuery(ctx, ruleUID)
			switch {
			case err != nil:
				slog.Warn("failed to auto-extract query", "rule_uid", ruleUID, "error", err)
			case dsUID != b.cfg.DatasourceUID:
				// Polled against the configured datasource it would fail on
				// every tick (a LogsQL rule against Prometheus, say). The ref
				// ID still picks the rule's own value out of the webhook's.
				slog.Debug("rule queries another datasource, repeating its webhook values instead",
					"rule_uid", ruleUID, "rule_datasource", dsUID, "datasource", b.cfg.DatasourceUID)
				return "", rqRefID
			default:
				return rqExpr, rqRefID
			}
		}
	}

	return "", ""
}

// alertKey is the active-map key of a: its alertname, or for an anonymous
// alert its fingerprint, so unrelated anonymous alerts do not collapse into a
// single activity.
func alertKey(a alert) string {
	if name := a.Labels["alertname"]; name != "" {
		return name
	}
	return a.Fingerprint
}

// labelSeverity reads the severity label in any case and returns critical,
// warning or info (none counts as info), or "" for a missing or unknown value.
func (b *Bridge) labelSeverity(a alert) string {
	switch sev := strings.ToLower(a.Labels[b.cfg.SeverityLabel]); sev {
	case pushward.SeverityCritical, pushward.SeverityWarning, pushward.SeverityInfo:
		return sev
	case severityNone:
		return pushward.SeverityInfo
	}
	return ""
}

// priorityFor is the activity priority for a. With PriorityFromSeverity on,
// critical gets the highest, info and none the low one (or the configured
// priority, if that is lower), anything else the configured priority.
func (b *Bridge) priorityFor(a alert) int {
	if !b.cfg.PriorityFromSeverity {
		return b.cfg.Priority
	}
	switch b.labelSeverity(a) {
	case pushward.SeverityCritical:
		return priorityCritical
	case pushward.SeverityInfo:
		return min(priorityLow, b.cfg.Priority)
	}
	return b.cfg.Priority
}

func (b *Bridge) resolveSeverity(a alert) string {
	if sev := b.labelSeverity(a); sev != "" {
		return sev
	}
	return b.cfg.DefaultSeverity
}

// resolveValues builds a multi-key value map from the webhook payload. For
// single-series alerts it returns a single-key map; for multi-series it returns
// N keys.
func (b *Bridge) resolveValues(a alert, preferredRefID, seriesLabel string) map[string]float64 {
	if len(a.Values) == 0 {
		return nil
	}

	if rid := a.Annotations["pushward_ref_id"]; rid != "" {
		preferredRefID = rid
	}

	label := a.Labels["alertname"]
	if label == "" {
		label = "Value"
	}
	// label becomes a timeline value-map key; the server rejects keys over
	// maxSeriesKeyRunes, so cap it as SeriesKey does for metric-derived keys.
	label = text.TruncateHard(label, maxSeriesKeyRunes)

	// Single ref ID match — use alertname as key for backward compatibility.
	if preferredRefID != "" {
		if v, ok := a.Values[preferredRefID]; ok {
			return map[string]float64{label: b.roundValue(v)}
		}
	}

	// Single value — use alertname as key.
	if len(a.Values) == 1 {
		for _, v := range a.Values {
			return map[string]float64{label: b.roundValue(v)}
		}
	}

	// Multi-value: use the webhook's ref ID keys directly. These are Grafana
	// expression ref IDs (A, B, C...), not ideal series labels, but the poller
	// will replace them with proper metric-derived keys on next tick.
	result := make(map[string]float64, len(a.Values))
	for k, v := range a.Values {
		result[k] = b.roundValue(v)
	}
	return result
}

// roundValue rounds a webhook value the way NewBridge's RoundingQuerier rounds
// the polled ones.
func (b *Bridge) roundValue(v float64) float64 {
	return RoundValue(v, b.decimals())
}

// decimals is how many places a timeline reading keeps (see TimelineDecimals).
func (b *Bridge) decimals() int {
	shown := 0
	if b.cfg.Decimals != nil {
		shown = *b.cfg.Decimals
	}
	return TimelineDecimals(shown)
}

func latestValues(history map[string][]pushward.HistoryPoint) map[string]float64 {
	values := make(map[string]float64, len(history))
	for key, points := range history {
		if len(points) > 0 {
			values[key] = points[len(points)-1].Value
		}
	}
	return values
}

func (b *Bridge) buildContent(a alert, severity string, values map[string]float64) pushward.Content {
	var value any
	if len(values) > 0 {
		value = values
	}

	content := pushward.Content{
		Template:    templateTimeline,
		Value:       value,
		Subtitle:    "Grafana",
		AccentColor: pushward.SeverityColor(severity),
		Icon:        pushward.SeverityIcon(severity, defaultWarningIcon),
		Scale:       b.cfg.Scale,
		Smoothing:   b.cfg.Smoothing,
		Decimals:    b.cfg.Decimals,
	}

	if v, ok := a.Annotations[annUnit]; ok {
		content.Unit = text.TruncateHard(v, maxUnitRunes)
	}

	if v, ok := a.Annotations["pushward_threshold"]; ok {
		if f, ok := parseAnnotationThreshold(v); ok {
			content.Thresholds = []pushward.Threshold{{
				Value: f,
				Color: pushward.SeverityColor(severity),
			}}
		}
	}

	if summary, ok := a.Annotations[annSummary]; ok {
		content.State = text.Truncate(summary, maxStateRunes)
	} else {
		content.State = text.Truncate(a.Labels["alertname"], maxStateRunes)
	}

	// A multi-series timeline defaults its headline to the alphabetically first
	// series; an alert annotation can name the series that should drive the
	// headline number and the high/low range instead. Set it whenever present (a
	// single-series timeline ignores it) so it also rides the poller-seeded path
	// where the firing webhook carried no values. Skipped past the server's
	// 32-rune cap so a stray value can't reject the whole update.
	if v := a.Annotations[annPrimarySeries]; v != "" && len([]rune(v)) <= maxSeriesKeyRunes {
		content.PrimarySeries = v
	}

	// No url_action / secondary_url_action here. The server accepts them on every
	// template, but the iOS timeline card is the one content view that does not
	// render an action row - not on the Lock Screen, not in the expanded island -
	// so they would ship as a feature that draws nothing. Adding the row to the
	// timeline template in pushward-ios is the prerequisite.

	return content
}

// buildAlertNotification builds the push notification for an alert. What it
// shares with the PushWard relay's Grafana webhook for a single alert: source,
// thread id ("grafana"), collapse id, title (the alert name), the subtitle,
// and the metadata (alertMetadata), from which the apps group an alert's
// pushes and read its labels, links and values. What it does not: the body is
// the summary alone, falling back to the alert name, though a resolved body
// starts with Resolved and the dot separator like the relay's, which is how
// the apps tell Firing from Resolved; there is no url or image; and level is
// the configured interruption level (passive/active/critical) for both the
// firing and resolved pushes, where an empty level defaults to active so a
// zero-value Config still alerts. The relay pushes per webhook, the plugin
// once per alert name when it starts firing and once when its last instance
// resolves, so a push's metadata names the instance and fingerprint the
// alert's first firing push did (a.pushedAs), and sendAlertNotification
// leaves the alert name out with Retract on resolve. The CollapseID keys per
// alertname so a firing push is replaced by its resolved push rather than
// stacking.
func buildAlertNotification(a alert, slug, alertname string, resolved bool, level string) pushward.SendNotificationRequest {
	if level == "" {
		level = pushward.LevelActive
	}

	subtitle := "Grafana"
	if instance := a.Labels["instance"]; instance != "" {
		subtitle = text.Truncate("Grafana · "+instance, maxNotifySubtitleRunes)
	}

	req := pushward.SendNotificationRequest{
		Title:      text.Truncate(alertname, maxNotifyTitleRunes),
		Subtitle:   subtitle,
		ThreadID:   "grafana",
		CollapseID: alertCollapseID(alertname),
		Source:     "grafana",
		Level:      level,
		Push:       pushward.BoolPtr(true),
		// Deep-links the notification into the timeline activity it accompanies.
		// A slug the caller does not own is rejected 422 BEFORE the notification
		// is persisted, so an empty slug here is deliberate rather than a miss:
		// callers pass "" whenever they cannot vouch for the activity still
		// existing, and losing the link beats losing the notification.
		ActivitySlug: slug,
		Metadata:     alertMetadata(a),
	}

	summary := a.Annotations[annSummary]
	if resolved {
		if summary != "" {
			req.Body = text.Truncate("Resolved · "+summary, maxNotifyBodyRunes)
		} else {
			// Not a bare "Resolved": the apps show a push with an alertname
			// in its metadata as firing unless its body starts with Resolved
			// and the dot separator. The relay's resolved body reads the same.
			req.Body = text.Truncate("Resolved · "+alertname, maxNotifyBodyRunes)
		}
	} else {
		if summary != "" {
			req.Body = text.Truncate(summary, maxNotifyBodyRunes)
		} else {
			// The server rejects an empty body (minLength 1), so fall back to the
			// alert name for a summary-less alert. alertname is never empty (the
			// caller substitutes "Grafana Alert" for anonymous alerts).
			req.Body = alertname
		}
	}
	return req
}

// alertCollapseID is the collapse id of an alert's pushes, shared by its
// firing and resolved push and what a retract takes back. Anonymous alerts
// share the fallback name, and with it one id.
func alertCollapseID(alertname string) string {
	if alertname == "" {
		alertname = "Grafana Alert"
	}
	return text.SlugHash("grafana", alertname, 6)
}

// sendResolved ends what the firing push of an alert left on the devices:
// it stops the acknowledge repeats first, then with RetractOnResolve takes
// the push back and sends the resolved push only when the retract reached no
// device. Never both: the retract lands late and would take the resolved
// push with it. retract false sends the resolved push in any case: the Live
// Activity did not end, or the alert fires again in the same payload.
// notifyOnly says whether the alert has no Live Activity.
//
// With retract the caller marked the id ended. A firing alert taken under it
// since, in another webhook, cleared the mark (firedAgain), and its push
// replaces the old one: then neither the retract nor the resolved push goes
// out. A queued retract under the id that finds the queue full or fails
// clears the mark too; with no alert tracked again under the id that is no
// re-fire, and the retract or resolved push still goes out.
func (b *Bridge) sendResolved(ctx context.Context, logger *slog.Logger, a alert, slug, tag, alertname string, notifyOnly, retract bool) {
	b.cancelAck(ctx, logger, alertname, tag, b.ackFor(notifyOnly))
	if retract && b.cfg.RetractOnResolve {
		if !b.stillEnded(alertname) {
			logger.Info("the alert fired again, its retract is dropped")
			return
		}
		rctx, cancel := context.WithTimeout(ctx, retractTimeout)
		retracted, _ := b.retractAlert(rctx, b.noRetryClient, logger, alertname, tag)
		cancel()
		if retracted || !b.stillEnded(alertname) {
			return
		}
	}
	b.sendAlertNotification(ctx, logger, a, slug, tag, alertname, true, false)
}

// sendAlertNotification sends a normal push notification for an alert. It is
// best-effort: a failure is logged and recorded on the /history surface but
// never darkens the timeline path. tag is the alert's activity slug, kept even
// when slug (the deep link) is dropped; a firing push sent with ack carries it
// so the resolve can stop the repeats without any stored state.
func (b *Bridge) sendAlertNotification(ctx context.Context, logger *slog.Logger, a alert, slug, tag, alertname string, resolved, ack bool) {
	req := b.alertPush(a, slug, alertname, resolved)

	if !resolved && ack {
		req.Acknowledge = &pushward.NotificationAcknowledge{RepeatSeconds: b.cfg.AckRepeat, ExpireSeconds: b.cfg.AckExpire}
		req.Tags = []string{tag}
	}
	if !resolved {
		b.mu.Lock()
		b.firedAgain(req.CollapseID)
		b.mu.Unlock()
	}

	// textNote says what happened to the alert text, for the delivery log.
	var textNote string
	sealed, err := SealNotification(b.cfg.E2EKey, b.cfg.E2EKeyError, &req)
	switch {
	case err != nil:
		// Never send the alert in the clear once a key is configured, and
		// never drop it either: the push still alerts, it just says nothing
		// about the alert until the key is fixed.
		logger.Error("cannot encrypt alert notification, sending it without the alert text", "error", err)
		contentFree(&req, resolved, contentFreeBody)
		textNote = "content-free: " + err.Error()
	case sealed:
		textNote = "encrypted"
	}

	ackNote, err := b.send(ctx, logger, &req)
	var he *pushward.HTTPError
	if sealed && errors.As(err, &he) && he.Code == pushward.ErrCodeNotificationEncryptionUnavailable {
		// The key belongs to an organization and PushWard has encryption
		// for organizations turned off. Same rule as an invalid key: the
		// alert still goes out, without its text.
		logger.Error("PushWard has not enabled encrypted notifications for organizations yet, sending the alert without its text: remove the encryption key in the PushWard plugin settings or use a personal integration key until it does", "error", err)
		contentFree(&req, resolved, contentFreeOrgBody)
		textNote = "content-free: PushWard has not enabled encryption for organizations yet"
		ackNote, err = b.send(ctx, logger, &req)
	}
	if err != nil {
		logger.Warn("failed to send alert notification", "resolved", resolved, "error", err)
		b.recordError()
		b.record(alertname, slug, "notify", false, err.Error())
		return
	}
	detail := []string{req.Level}
	for _, d := range []string{textNote, ackNote} {
		if d != "" {
			detail = append(detail, d)
		}
	}
	b.recordPushSent()
	b.record(alertname, slug, "notified", true, strings.Join(detail, ", "))
}

// sendResolvedRow adds the resolved notification of a to the inbox without
// pushing it to any device, for an alert whose end the user heard of already:
// the apps list it once they sync, and stop counting the instance it names as
// firing. Not with an encryption key configured: the notification would go
// without its metadata and file under no alert, and the pushes it answers
// carried none either. Sent once, not retried: a webhook can owe many rows,
// and one that waited out a rate limit would hold up the alerts after it.
func (b *Bridge) sendResolvedRow(ctx context.Context, logger *slog.Logger, a alert, alertname string) {
	if b.cfg.E2EKey != nil || b.cfg.E2EKeyError != "" {
		return
	}
	if err := b.noRetryClient.SendNotification(ctx, b.resolvedRow(a, alertname)); err != nil {
		logger.Warn("failed to add the resolved notification to the inbox", "error", err)
		b.recordError()
		b.record(alertname, "", "notify", false, err.Error())
		return
	}
	b.record(alertname, "", "notified", true, "inbox only")
}

// alertPush is the push about a as these settings send it: built by
// buildAlertNotification at the configured level, and with RetractOnResolve
// on, without the alert name in its metadata. A retracted push stays in the
// apps' history with its firing body, and no resolved push follows it. With
// the alert name the apps would show that alert firing for good; without it
// they list these pushes by thread, as before they carried metadata.
func (b *Bridge) alertPush(a alert, slug, alertname string, resolved bool) pushward.SendNotificationRequest {
	req := buildAlertNotification(a, slug, alertname, resolved, b.cfg.NotifyLevel)
	if b.cfg.RetractOnResolve {
		delete(req.Metadata, "alertname")
	}
	return req
}

// resolvedRow is the resolved notification of a as a row the inbox gets
// without a push to any device.
func (b *Bridge) resolvedRow(a alert, alertname string) pushward.SendNotificationRequest {
	req := b.alertPush(a, "", alertname, true)
	req.Push = pushward.BoolPtr(false)
	return req
}

// The test push of the Connect page is about an alert of its own: one name
// and one fingerprint for every press.
const (
	testAlertName   = "PushWard test"
	testFingerprint = "pushward-test"
	testSummary     = "Your Grafana → PushWard connection works."
)

// SealError is SendTestNotification failing to seal its push, which then is
// not sent.
type SealError struct{ Err error }

func (e SealError) Error() string { return e.Err.Error() }
func (e SealError) Unwrap() error { return e.Err }

// SendTestNotification sends the Connect page's test push and reports
// whether it went sealed; an error is the push's. The push is the firing push
// of an alert named testAlertName, as these settings send an alert push, so
// it shows what one looks like. The apps count an alert push as firing until
// a resolved one of the same alert and instance follows it, and nothing ever
// resolves a test, so its resolved row follows at once (resolvedRow): the
// inbox lists it, no device is pushed, and it counts as a second notification
// on the account's plan. Every press goes under the same identity, so the
// newest of them is always that resolved row. Sealed, the push carries no
// metadata, as a sealed alert push, and gets no row: it would file under no
// alert. Unlike an alert push, the test never falls back to a content-free
// send: a key that does not seal fails it with a SealError.
func (b *Bridge) SendTestNotification(ctx context.Context) (sealed bool, err error) {
	a := alert{
		Status:      alertStatusFiring,
		Labels:      map[string]string{"alertname": testAlertName},
		Annotations: map[string]string{annSummary: testSummary},
		Fingerprint: testFingerprint,
	}
	req := b.alertPush(a, "", testAlertName, false)
	sealed, err = SealNotification(b.cfg.E2EKey, b.cfg.E2EKeyError, &req)
	if err != nil {
		return false, SealError{err}
	}
	if err := b.pwClient.SendNotification(ctx, req); err != nil || sealed {
		return sealed, err
	}
	if err := b.pwClient.SendNotification(ctx, b.resolvedRow(a, testAlertName)); err != nil {
		slog.Warn("failed to add the test's resolved notification to the inbox, the app counts the test as firing until a later one goes through", "error", err)
	}
	return false, nil
}

// send posts req. When the server refuses only its acknowledge, it sends req
// once more without it, dropping Acknowledge and Tags from req: losing the
// repeat beats losing the alert. note says how the acknowledge fared, for the
// delivery log.
func (b *Bridge) send(ctx context.Context, logger *slog.Logger, req *pushward.SendNotificationRequest) (note string, err error) {
	err = b.pwClient.SendNotification(ctx, *req)
	if req.Acknowledge == nil {
		return "", err
	}
	if reason := ackRefusal(err); reason != "" {
		logger.Warn("acknowledge refused, sending the alert without it", "reason", reason, "error", err)
		req.Acknowledge, req.Tags = nil, nil
		return "ack refused: " + reason, b.pwClient.SendNotification(ctx, *req)
	}
	if err != nil {
		return "", err
	}
	return "ack", nil
}

// ackOn reports whether acknowledge is configured at a level that allows it.
// It is what the pushes of alerts without a Live Activity follow.
func (b *Bridge) ackOn() bool {
	return b.cfg.Ack && b.cfg.NotifyLevel != pushward.LevelPassive
}

// ackEnabled reports whether the firing AlsoNotify push of an alert with a
// Live Activity is sent with acknowledge.
func (b *Bridge) ackEnabled() bool {
	return b.cfg.AlsoNotify && b.ackOn()
}

// ackFor is ackOn for an alert without a Live Activity, ackEnabled otherwise.
func (b *Bridge) ackFor(notifyOnly bool) bool {
	if notifyOnly {
		return b.ackOn()
	}
	return b.ackEnabled()
}

// retractFor is ackFor for RetractOnResolve: whether the alert sent a push
// that a retract would take back.
func (b *Bridge) retractFor(notifyOnly bool) bool {
	return b.cfg.RetractOnResolve && (notifyOnly || b.cfg.AlsoNotify)
}

// rowsFor reports whether the resolves of an alert answer its pushes with
// what the apps file under the alert: its pushes go out (notifyOnly, or
// AlsoNotify) and name it (no RetractOnResolve, whose retract takes them back
// instead).
func (b *Bridge) rowsFor(notifyOnly bool) bool {
	return (notifyOnly || b.cfg.AlsoNotify) && !b.cfg.RetractOnResolve
}

// ackRefusal returns why the server refused an acknowledged send, when sending
// it again without acknowledge can get it through: the receipt cap, receipts
// switched off, the acknowledge rules, or the pw_ack button pushing an
// encrypted payload past its limit. It returns "" for everything else (bad
// key, quota, 5xx, network), where a second send would fail the same way.
func ackRefusal(err error) string {
	var he *pushward.HTTPError
	if !errors.As(err, &he) {
		return ""
	}
	switch he.StatusCode {
	case http.StatusConflict:
		if he.Code == pushward.ErrCodeNotificationReceiptLimit {
			return he.Code
		}
	case http.StatusBadRequest:
		if he.Code == pushward.ErrCodeNotificationInvalid {
			return he.Code
		}
	case http.StatusUnprocessableEntity:
		switch he.Code {
		case "":
			return "status 422"
		case pushward.ErrCodeNotificationReceiptDisabled,
			pushward.ErrCodeNotificationAnswerURLUnavailable,
			pushward.ErrCodeNotificationEncryptedTooLarge:
			return he.Code
		}
	}
	return ""
}

// cancelAck stops the repeats of the acknowledged push sent for the alert
// tagged tag. It has to run before the resolved push: the repeats share its
// collapse id, so one landing after it would replace "Resolved" with the
// firing text again. ack says whether that push asked for acknowledge; without
// it there is nothing to stop and no call is made. Bounded by
// ackCancelTimeout; a failure is only logged.
func (b *Bridge) cancelAck(ctx context.Context, logger *slog.Logger, alertname, tag string, ack bool) {
	if !ack {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, ackCancelTimeout)
	defer cancel()
	n, err := b.pwClient.CancelNotificationReceiptsByTag(ctx, tag)
	if err != nil {
		logger.Warn("failed to stop acknowledge repeats", "error", err)
		b.record(alertname, tag, "ack-cancel", false, err.Error())
		return
	}
	b.record(alertname, tag, "ack-canceled", true, strconv.Itoa(n))
}

// retractAlert takes back the pushes shown under the alert's collapse id on
// every device of the account with c and reports whether the retract went to
// any device. Bounded by ctx; a failure is logged and returned.
func (b *Bridge) retractAlert(ctx context.Context, c *pushward.Client, logger *slog.Logger, alertname, tag string) (bool, error) {
	n, err := c.RetractNotifications(ctx, alertCollapseID(alertname))
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause // say why ctx ended, not just that it did
		}
		logger.Warn("failed to retract the alert push", "error", err)
		b.record(alertname, tag, "retract", false, err.Error())
		return false, err
	}
	b.record(alertname, tag, "retracted", true, strconv.Itoa(n))
	return n > 0, nil
}

// queueRetract hands the retract of an alert's push to the retract queue,
// for the paths that end an alert without a resolved push to fall back on
// (untracked resolve, sweep, End, a resolve that overtook the firing push).
// They never wait on it, and its throttled retracts are tried again instead
// of lost. The caller marked the id ended; a firing alert taken to push under
// it since cleared the mark and keeps its push. A full or stopped queue drops
// the retract, logged.
func (b *Bridge) queueRetract(logger *slog.Logger, alertname, tag string) {
	id := alertCollapseID(alertname)
	b.mu.Lock()
	mark, ok := b.ended[id]
	queued := false
	if ok && !b.retractsClosed {
		select {
		case b.retracts <- retractJob{logger: logger, alertname: alertname, tag: tag, mark: mark, deadline: time.Now().Add(retractWait)}:
			queued = true
		default:
			delete(b.ended, id) // never tried, so a later resolve may
		}
	}
	closed := b.retractsClosed
	b.mu.Unlock()
	switch {
	case queued:
	case !ok:
		logger.Info("the alert fired again, its retract is dropped")
	case closed:
		logger.Warn("plugin stopping, the alert push stays up")
		b.record(alertname, tag, "retract", false, "plugin stopping")
	default:
		logger.Warn("retract queue full, the alert push stays up", "cap", retractQueueCap)
		b.record(alertname, tag, "retract", false, "retract queue full")
	}
}

// startRetracts runs the queued retracts one at a time until ctx ends. Each
// goes through pwClient, which waits out a 429's Retry-After, so the queue
// paces itself to the account's rate limit instead of losing every retract
// past the burst.
func (b *Bridge) startRetracts(ctx context.Context) {
	b.bgWg.Add(1)
	go func() {
		defer b.bgWg.Done()
		for {
			select {
			case <-ctx.Done():
				b.closeRetracts()
				return
			case j := <-b.retracts:
				if ctx.Err() != nil { // Stop came with j ready
					b.closeRetracts(j)
					return
				}
				b.runRetract(ctx, j)
			}
		}
	}()
}

// closeRetracts stops the queue taking retracts and drops pending and the
// queued ones, recorded. Under b.mu, so a retract queued at the same time is
// either drained here or finds the queue closed.
func (b *Bridge) closeRetracts(pending ...retractJob) {
	b.mu.Lock()
	b.retractsClosed = true
	for len(b.retracts) > 0 {
		pending = append(pending, <-b.retracts)
	}
	b.mu.Unlock()
	for _, j := range pending {
		j.logger.Warn("plugin stopping with the retract still queued, the alert push stays up")
		b.record(j.alertname, j.tag, "retract", false, "plugin stopping")
	}
}

// runRetract makes the queued retract j, given up at its deadline. It is
// skipped, or stopped while it waits out a 429, once a firing alert is taken
// to push under its collapse id: it would take that push down. One that fails
// forgets the id, so a later resolve tries again.
func (b *Bridge) runRetract(ctx context.Context, j retractJob) {
	id := alertCollapseID(j.alertname)
	ctx, cancel := context.WithDeadline(ctx, j.deadline)
	defer cancel()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	b.mu.Lock()
	if !b.ended[id].Equal(j.mark) {
		b.mu.Unlock()
		j.logger.Info("the alert fired again, its retract is dropped")
		return
	}
	b.retracting, b.cancelRetract = id, stop
	b.mu.Unlock()

	_, err := b.retractAlert(ctx, b.pwClient, j.logger, j.alertname, j.tag)

	b.mu.Lock()
	b.retracting, b.cancelRetract = "", nil
	if err != nil && b.ended[id].Equal(j.mark) {
		delete(b.ended, id)
	}
	b.mu.Unlock()
}

// firedAgain forgets that this instance ended the alert pushes under
// collapse id and stops a queued retract of them: a firing push goes out
// under id again. The caller holds b.mu.
func (b *Bridge) firedAgain(id string) {
	delete(b.ended, id)
	if b.retracting == id {
		b.cancelRetract(errFiredAgain)
	}
}

// stillEnded reports whether the alert pushes under alertname's collapse id
// are still ended: marked so, or the mark is gone with no alert tracked again
// to push under the id. A full retract queue or a failed queued retract drops
// the mark too, and that is no re-fire.
func (b *Bridge) stillEnded(alertname string) bool {
	id := alertCollapseID(alertname)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.ended[id]; ok {
		return true
	}
	for _, s := range b.active {
		// handleFiring's guard on firedAgain.
		if (s.notifyOnly || b.cfg.AlsoNotify) && alertCollapseID(s.alertname) == id {
			return false
		}
	}
	return true
}

// endedOnce records that this instance ended the alert pushes under
// collapse id and reports whether that is news: false when it had ended them
// already with no firing alert taken to push under id since. The caller holds
// b.mu.
func (b *Bridge) endedOnce(id string) bool {
	return markOnce(b.ended, id)
}

// markOnce records key in m with the time and reports whether it is new
// there. m holds at most activeAlertCap keys; the oldest goes first.
func markOnce(m map[string]time.Time, key string) bool {
	if _, ok := m[key]; ok {
		return false
	}
	makeRoom(m, func(at time.Time) time.Time { return at })
	m[key] = time.Now()
	return true
}

// markPushedNoActivity records in pushedNoActivity that the firing push of a,
// under key, went out without a Live Activity, and reports whether that is
// news. When it went out already, only the time is renewed: the identity
// stays the one of the push the devices got. The caller holds b.mu.
func (b *Bridge) markPushedNoActivity(key string, a alert) bool {
	if p, ok := b.pushedNoActivity[key]; ok {
		p.at = time.Now()
		b.pushedNoActivity[key] = p
		return false
	}
	makeRoom(b.pushedNoActivity, func(p firingPush) time.Time { return p.at })
	b.pushedNoActivity[key] = firingPush{at: time.Now(), as: identityOf(a)}
	return true
}

// markStanding records in standing that the firing push of the alert under
// key, which went out with identity as, still stands on the devices with
// nothing tracking it. The caller holds b.mu.
func (b *Bridge) markStanding(key string, as *pushIdentity) {
	if _, ok := b.standing[key]; !ok {
		makeRoom(b.standing, func(p firingPush) time.Time { return p.at })
	}
	b.standing[key] = firingPush{at: time.Now(), as: as}
}

// markGuessed records in guessed that the identity of the firing push of the
// alert under slug is not known, forgetting the instances answered under an
// earlier guess. The caller holds b.mu.
func (b *Bridge) markGuessed(slug string) {
	if _, ok := b.guessed[slug]; !ok {
		makeRoom(b.guessed, func(g *guess) time.Time { return g.at })
	}
	b.guessed[slug] = &guess{at: time.Now(), made: true, answered: make(map[string]struct{}, 1)}
}

// keepGuess returns the entry of guessed under slug, adding one that is no
// guess (not made) when there is none. The caller holds b.mu.
func (b *Bridge) keepGuess(slug string) *guess {
	g := b.guessed[slug]
	if g == nil {
		makeRoom(b.guessed, func(g *guess) time.Time { return g.at })
		g = &guess{at: time.Now(), answered: make(map[string]struct{}, 1)}
		b.guessed[slug] = g
	}
	return g
}

// answerGuess reports whether the resolve of the instance id under slug is
// its first since the guess under slug, and records it. False when no guess
// was made under slug, or past its cap (see answer). The caller holds b.mu.
func (b *Bridge) answerGuess(slug string, id *pushIdentity) bool {
	g := b.guessed[slug]
	return g != nil && g.made && g.answer(id.key())
}

// answer records the instance key as answered and reports whether that is
// news. Past guessAnswerCap instances it records none and answers false, so
// the rows of one slug stop there.
func (g *guess) answer(key string) bool {
	if _, ok := g.answered[key]; ok || len(g.answered) >= guessAnswerCap {
		return false
	}
	g.answered[key] = struct{}{}
	return true
}

// firedBefore reports whether a started firing, by its startsAt, before this
// instance of the plugin did: an earlier one (before a settings save, a
// Grafana restart or an upgrade) may have sent its firing push under a's
// identity, which this one cannot know. A start time that does not parse
// says no.
func (b *Bridge) firedBefore(a alert) bool {
	t, err := time.Parse(time.RFC3339Nano, a.StartsAt)
	return err == nil && t.Before(b.started)
}

// guessRow reports whether the resolve of a, untracked with no firing push
// this instance knows of, adds a resolved row under a's own identity, and
// records it: a guess stands under slug, or a fired before this instance
// started, and the key of a is not answered yet. The caller holds b.mu.
func (b *Bridge) guessRow(slug string, a alert) bool {
	if b.firedBefore(a) {
		return b.keepGuess(slug).answer(identityOf(a).key())
	}
	return b.answerGuess(slug, identityOf(a))
}

// ownRow reports whether the resolve of a, whose resolved push or row goes
// under as (the identity of a firing push this instance knows of), owes a
// resolved row under a's own identity too, and records it: a fired before
// this instance started, so an earlier instance may have pushed under it,
// and nothing this instance sent under the slug answered its key yet. The
// key of as counts as answered. The caller holds b.mu.
func (b *Bridge) ownRow(slug string, a alert, as *pushIdentity) bool {
	if !b.firedBefore(a) {
		return false
	}
	g := b.keepGuess(slug)
	if as != nil {
		g.answer(as.key())
	}
	return g.answer(identityOf(a).key())
}

// makeRoom deletes the oldest entry of m, by at, once m holds activeAlertCap.
func makeRoom[V any](m map[string]V, at func(V) time.Time) {
	if len(m) < activeAlertCap {
		return
	}
	var oldest string
	for k, v := range m {
		if oldest == "" || at(v).Before(at(m[oldest])) {
			oldest = k
		}
	}
	delete(m, oldest)
}

// SealNotification moves req's title, subtitle and body into an end-to-end
// envelope under k and reports whether it did. It drops req's metadata too:
// the envelope leaves it readable, and an alert's (alertMetadata) repeats the
// name, labels and summary the envelope hides. With no key configured
// (k nil, keyErr empty) req goes out as it is. A configured key that did not
// parse (keyErr) or a seal that fails returns an error and leaves req
// unchanged, so the caller decides what to send in its place.
func SealNotification(k *e2e.Key, keyErr string, req *pushward.SendNotificationRequest) (bool, error) {
	if keyErr != "" {
		return false, errors.New("encryption key invalid: " + keyErr)
	}
	if k == nil {
		return false, nil
	}
	if err := e2e.SealRequest(k, req); err != nil {
		return false, err
	}
	req.Metadata = nil
	return true, nil
}

// contentFree replaces the alert text of req, sealed or not, with a fixed
// notice whose body is body, and drops its metadata. What stays is what a
// sealed push carries readable anyway (level, thread and collapse ids, deep
// link, acknowledge).
func contentFree(req *pushward.SendNotificationRequest, resolved bool, body string) {
	req.Title = contentFreeFiring
	if resolved {
		req.Title = contentFreeResolved
	}
	req.Subtitle, req.Body, req.URL, req.Encrypted = "", body, "", ""
	req.Metadata = nil
}

// ruleUIDFor extracts the Grafana alert-rule UID from an alert's generatorURL,
// returning "" when no resolver is configured or the URL doesn't match. Stored
// on the alertState so the management UI can build a precise silence matcher
// (__alert_rule_uid__) for the in-UI "Silence" action.
func (b *Bridge) ruleUIDFor(a alert) string {
	if b.grafanaClient == nil {
		return ""
	}
	return b.grafanaClient.ExtractRuleUID(a.GeneratorURL)
}

// ActiveAlert is a read-only snapshot of one tracked alert, exposed to the
// management UI so a row can build silence matchers (ruleUID preferred,
// alertname as fallback).
type ActiveAlert struct {
	Slug      string `json:"slug"`
	AlertName string `json:"alertname"`
	RuleUID   string `json:"ruleUid"`
}

// ActiveAlerts returns a snapshot of the currently tracked alerts that have a
// Live Activity. Used by the /active resource route so the Activities page can
// map an activity slug back to the alert identity needed to silence it.
func (b *Bridge) ActiveAlerts() []ActiveAlert {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]ActiveAlert, 0, len(b.active))
	for _, st := range b.active {
		if st.notifyOnly {
			continue
		}
		out = append(out, ActiveAlert{Slug: st.slug, AlertName: st.alertname, RuleUID: st.ruleUID})
	}
	return out
}

// Forget drops the alert tracked under slug (if any) and stops its poller, so a
// user-initiated "End" from the management UI isn't resurrected by the next
// poll or alertmanager backstop. It waits for the poller goroutine to exit
// before returning (StopAndWait), so the caller's subsequent terminal ENDED
// patch can't be overtaken by an in-flight steady-state ongoing patch. Returns
// whether an entry was found. With acknowledge on it also stops the repeats of
// the alert's push, whose tag is the slug. An alert without a Live Activity is
// never matched: the activity being ended is not its own.
func (b *Bridge) Forget(ctx context.Context, slug string) bool {
	b.mu.Lock()
	var key, alertname string
	var pushedAs *pushIdentity
	for k, st := range b.active {
		if st.slug == slug && !st.notifyOnly {
			key, alertname, pushedAs = k, st.alertname, st.pushedAs
			break
		}
	}
	markOnce(b.endedSlugs, slug)
	// Only a tracked alert says which push to take back.
	var retract bool
	if key != "" {
		delete(b.active, key)
		retract = b.retractFor(false) && b.endedOnce(alertCollapseID(alertname))
		if b.cfg.AlsoNotify {
			// Nothing says the alert resolved yet; its resolve answers the
			// firing push, quietly (handleResolved).
			b.markStanding(key, pushedAs)
		}
	} else if b.cfg.AlsoNotify {
		// Not tracked, as after a restart: which instance the push named is
		// not known, so each one's resolve adds its row.
		b.markGuessed(slug)
	}
	b.mu.Unlock()
	if b.poller != nil {
		// Always StopAndWait (even when the entry was already gone): a poller may
		// still be running for this slug, and draining it before the caller ends
		// the activity is what closes the resurrection window.
		b.poller.StopAndWait(slug)
	}
	logger := slog.With("slug", slug)
	b.cancelAck(ctx, logger, alertname, slug, b.ackEnabled())
	if retract {
		b.queueRetract(logger, alertname, slug)
	}
	return key != ""
}

func (b *Bridge) fetchHistoryAll(ctx context.Context, logger *slog.Logger, expr, seriesLabel string) map[string][]pushward.HistoryPoint {
	now := time.Now()
	step := b.cfg.HistoryWindow / 120
	if step < 15*time.Second {
		step = 15 * time.Second
	}

	allSeries, err := b.metricsClient.QueryRangeAll(ctx, expr, now.Add(-b.cfg.HistoryWindow), now, step)
	if err != nil {
		logger.Warn("failed to fetch history", "error", err)
		return nil
	}

	if len(allSeries) == 0 {
		return nil
	}

	history := make(map[string][]pushward.HistoryPoint, len(allSeries))
	for _, s := range allSeries {
		key := SeriesKey(s.Labels, seriesLabel)
		history[key] = s.Points
	}
	return history
}

func makeSlug(alertname string) string {
	return text.SlugHash("grafana", alertname, 8)
}

// startSweeper runs a background goroutine that removes stale entries from the
// active alerts map when Grafana fails to send a resolved webhook.
func (b *Bridge) startSweeper(ctx context.Context, maxAge time.Duration) {
	if maxAge <= 0 {
		return
	}
	b.bgWg.Add(1)
	go func() {
		defer b.bgWg.Done()
		ticker := time.NewTicker(maxAge / 2)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				b.sweepStale(ctx, maxAge)
			}
		}
	}()
}

func (b *Bridge) sweepStale(ctx context.Context, maxAge time.Duration) {
	now := time.Now()
	var swept, retract []alertState
	b.mu.Lock()
	for name, state := range b.active {
		if now.Sub(state.lastSeen) > maxAge {
			slog.Info("sweeping stale alert", "alertname", name, "slug", state.slug)
			b.poller.Stop(state.slug)
			delete(b.active, name)
			swept = append(swept, *state)
			// Once per collapse id: the account shares a small retract budget.
			if b.retractFor(state.notifyOnly) && b.endedOnce(alertCollapseID(state.alertname)) {
				retract = append(retract, *state)
			}
			// A resolve that still comes answers the firing push.
			if state.notifyOnly || b.cfg.AlsoNotify {
				b.markStanding(name, state.pushedAs)
			}
		}
	}
	for key, p := range b.pushedNoActivity {
		if now.Sub(p.at) > maxAge {
			delete(b.pushedNoActivity, key)
			b.markStanding(key, p.as)
		}
	}
	b.mu.Unlock()
	// Outside b.mu: each cancel is a network call.
	for _, st := range swept {
		b.cancelAck(ctx, slog.With("alertname", st.alertname, "slug", st.slug), st.alertname, st.slug, b.ackFor(st.notifyOnly))
	}
	for _, st := range retract {
		b.queueRetract(slog.With("alertname", st.alertname, "slug", st.slug), st.alertname, st.slug)
	}
}

// startAlertChecker runs a background goroutine that periodically queries the
// Grafana alertmanager API to detect resolved alerts when webhooks are missed.
// Requires the Grafana resolver to be configured.
func (b *Bridge) startAlertChecker(ctx context.Context, interval time.Duration) {
	if b.grafanaClient == nil || interval <= 0 {
		return
	}
	slog.Info("alert state checker enabled", "interval", interval)
	b.bgWg.Add(1)
	go func() {
		defer b.bgWg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				b.checkAlertStates(ctx)
			}
		}
	}()
}

// checkAlertStates ends the tracked alerts the Grafana alertmanager no longer
// holds active. Without the IAM token it does nothing (fails closed), and a
// list it could not read skips the whole sweep.
func (b *Bridge) checkAlertStates(ctx context.Context) {
	if !b.grafanaClient.HasToken() {
		return
	}
	// Snapshot before the list is read: an alert that fires again after the
	// snapshot bumps lastSeen, which the end below checks.
	b.mu.Lock()
	type entry struct {
		name  string
		state alertState // copy
	}
	entries := make([]entry, 0, len(b.active))
	for name, state := range b.active {
		// Anonymous alerts are keyed by fingerprint and have no alertname
		// to look up; the sweeper's staleTimeout reaps them instead.
		if state.alertname != "" {
			entries = append(entries, entry{name: name, state: *state})
		}
	}
	b.mu.Unlock()
	if len(entries) == 0 {
		return
	}
	firingNames, err := b.grafanaClient.FiringAlertNames(ctx)
	if err != nil {
		slog.Warn("alert state check failed, skipping this sweep", "error", err)
		return
	}

	for _, e := range entries {
		if firingNames[e.state.alertname] {
			continue
		}

		// Alert is no longer firing — end the activity.
		b.mu.Lock()
		cur, stillActive := b.active[e.name]
		// Only end if the entry hasn't been refreshed since our snapshot: a
		// firing webhook that re-fired the alert during the out-of-lock check
		// bumps lastSeen, and we must not tear down that fresh activity/poller.
		if stillActive && cur.lastSeen.Equal(e.state.lastSeen) {
			delete(b.active, e.name)
			markOnce(b.endedSlugs, cur.slug)
			if b.retractFor(cur.notifyOnly) {
				b.endedOnce(alertCollapseID(cur.alertname))
			}
			if b.rowsFor(cur.notifyOnly) && cur.pushedAs != nil {
				// The resolved push below answers it: Grafana's late resolve
				// of that instance owes no row (guessRow).
				b.keepGuess(cur.slug).answer(cur.pushedAs.key())
			}
		} else {
			stillActive = false
		}
		b.mu.Unlock()

		if !stillActive {
			continue // resolved by webhook, or re-fired during the check
		}

		if e.state.notifyOnly {
			// No activity to end: send the resolved push the missed webhook
			// would have, with only the alert name and its firing push's
			// identity to go on.
			logger := slog.With("alertname", e.state.alertname, "slug", e.state.slug)
			b.sendResolved(ctx, logger, namedAlert(e.state.alertname, e.state.pushedAs), "", e.state.slug, e.state.alertname, true, true)
			continue
		}

		b.poller.StopAndWait(e.state.slug) // before the ENDED update, as in handleResolved
		b.endAlertActivity(ctx, e.state.alertname, &e.state)
	}
}

// endAlertActivity sends an ENDED update for an alert that is no longer firing.
func (b *Bridge) endAlertActivity(ctx context.Context, alertname string, state *alertState) {
	logger := slog.With("alertname", alertname, "slug", state.slug)

	values := b.finalValues(ctx, state.expr, state.seriesLabel, state.lastValues)
	values, _ = capSeries(values, state.primary)

	content := pushward.Content{
		Template:    templateTimeline,
		Subtitle:    "Grafana",
		Icon:        resolvedIcon,
		AccentColor: pushward.ColorGreen,
		State:       "Resolved",
		Scale:       b.cfg.Scale,
		Smoothing:   b.cfg.Smoothing,
		Decimals:    b.cfg.Decimals,
	}
	// No link fields here: they are omitempty, so merge-patch preserves whatever
	// the firing update stored (panel + rule). Re-sending only the rule link
	// would overwrite the panel slot while the stored rule survives in the
	// secondary, leaving two identical buttons.
	if len(values) > 0 {
		content.Value = any(values)
	}

	ended := true
	if err := b.pwClient.UpdateActivity(ctx, state.slug, pushward.UpdateRequest{
		State:   pushward.StateEnded,
		Content: content,
	}); err != nil {
		ended = false
		logger.Error("failed to end resolved activity", "error", err)
		b.recordError()
		b.record(alertname, state.slug, "resolved", false, err.Error())
	} else {
		logger.Info("activity ended (alert no longer firing)")
		b.recordPushSent()
		b.record(alertname, state.slug, "resolved", true, "alert no longer firing")
	}

	// Also notify on the backstop resolve so a dropped resolved-webhook still
	// alerts the user. There is no webhook payload here, so the push carries only
	// the alert name (no instance/summary): subtitle "Grafana", body Resolved
	// and the alert name. Not retracted when the activity is still up, as in
	// handleResolved.
	if b.cfg.AlsoNotify {
		b.sendResolved(ctx, logger, namedAlert(alertname, state.pushedAs), state.slug, state.slug, alertname, false, ended)
	}
}

// namedAlert is the alert a resolve without a webhook goes on: all the
// backstop knows of it is its name and the identity its firing push went out
// with (nil when not known), which its resolved push carries so the apps
// take it for the end of that alert.
func namedAlert(alertname string, pushedAs *pushIdentity) alert {
	a := alert{Status: alertStatusResolved, Labels: map[string]string{"alertname": alertname}}
	return a.withIdentity(pushedAs)
}

// record forwards a delivery outcome to the optional DeliveryLogger.
func (b *Bridge) record(alertname, slug, action string, ok bool, detail string) {
	if b.deliveryLog != nil {
		b.deliveryLog.Log(alertname, slug, action, ok, detail)
	}
}

func (b *Bridge) recordActivityCreated() {
	if b.metrics != nil {
		b.metrics.IncActivitiesCreated()
	}
}

func (b *Bridge) recordPushSent() {
	if b.metrics != nil {
		b.metrics.IncPushesSent()
	}
}

func (b *Bridge) recordError() {
	if b.metrics != nil {
		b.metrics.IncErrors()
	}
}

func parseAnnotationThreshold(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "> <!=")
	s = strings.TrimSpace(s)
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}
